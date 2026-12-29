// Package calmail hands the calendar part of a delivered message to a
// calendar server (SyncBinder): invitations, changes, cancellations and
// answers (iMIP, RFC 6047). The message itself is delivered as ever;
// whether the calendar server answers never holds it up.
//
// A message with such a part leaves one record in the admin store and
// one entry in the due queue "calendar" (model.CalendarQueue):
//
//	"kv.calendar/msg/<account>/<id>"  the record (Message), never changed
//	"ix.calendar/<nn>"                "<due>/<account>/<id>/<attempts>"
//
// One worker of the cluster, the holder of the queue's lease, hands them
// in and removes them. Handing one in twice is harmless at the other
// end, so an interrupted attempt is simply made again.
package calmail

import (
	"bytes"
	"slices"
	"strings"
	"time"

	"shardpost/internal/charset"
	"shardpost/internal/mailmeta"
	"shardpost/internal/mimepart"
)

const mediaCalendar = "text/calendar"

// Message is what the calendar server is told about a message.
type Message struct {
	// Account is the canonical name of the account the message was
	// delivered to.
	Account   string `json:"account"`
	MessageID string `json:"message_id,omitempty"`
	// From is the address of the header field From; empty when there is
	// not exactly one.
	From string `json:"from,omitempty"`
	// Authenticated reports whether the message is proved to come from
	// the domain of From (DMARC, see Extract).
	Authenticated bool `json:"authenticated,omitempty"`
	// Calendar is the decoded part, in UTF-8.
	Calendar string `json:"calendar"`

	// Received is when the message was delivered; it bounds the retries
	// and is not handed over.
	Received time.Time `json:"received,omitzero"`
}

// Extract returns the calendar part of a message, nil without one. A
// part counts when it is text/calendar and names a method (RFC 6047
// 2.4), in its Content-Type or in the calendar: without one it is a
// calendar somebody sent, not a message about an event.
//
// authserv is the name of the server whose Authentication-Results (RFC
// 8601) are believed. That server has to remove the fields that arrive
// under its name (RFC 8601 5). "" believes none.
func Extract(raw []byte, authserv string) *Message {
	root, err := mimepart.Parse(raw)
	if err != nil {
		return nil
	}

	text := calendarPart(root)
	if text == "" {
		return nil
	}

	m := &Message{Calendar: text}

	if ids := mailmeta.MessageIDs(root.Header.Get("Message-ID")); len(ids) > 0 {
		m.MessageID = ids[0]
	}

	from := root.Header.Values("From")
	if len(from) != 1 {
		return m
	}

	list := mailmeta.ParseAddressList(from[0])
	if len(list) != 1 || list[0].Mailbox == "" || list[0].Host == "" || strings.ContainsAny(list[0].Mailbox, "@ \t\"\\<>") {
		return m // also an address that reads as another one without its quotes
	}

	m.From = list[0].Mailbox + "@" + list[0].Host
	m.Authenticated = authserv != "" && wellFormed(raw) && dmarcPass(root.Header.Values("Authentication-Results"), authserv, list[0].Host)

	return m
}

// calendarPart is the text of the first part about an event.
func calendarPart(root *mimepart.Part) string {
	for _, p := range mimepart.Leaves(root) {
		if p.MediaType != mediaCalendar {
			continue
		}

		b, ok := p.Decoded()
		if !ok {
			continue
		}

		text := charset.ToUTF8(b, p.Params["charset"])
		if p.Params["method"] != "" || hasMethod(text) {
			return text
		}
	}

	return ""
}

// hasMethod reports whether a calendar has a METHOD property.
func hasMethod(text string) bool {
	for line := range strings.Lines(text) {
		if len(line) > 7 && strings.EqualFold(line[:7], "METHOD:") {
			return true
		}
	}

	return false
}

// wellFormed reports whether every line of a header is a field or
// continues one. A mail server may take the first other line for the
// end of the header, and then has not looked at the fields after it.
func wellFormed(raw []byte) bool {
	first := true

	for line := range bytes.Lines(raw) {
		if len(bytes.TrimRight(line, "\r\n")) == 0 {
			return true
		}

		if folded := line[0] == ' ' || line[0] == '\t'; folded && first || !folded && bytes.IndexByte(line, ':') <= 0 {
			return false
		}

		first = false
	}

	return true
}

// claims reports whether a field begins with the bare name of a server.
// Another spelling, with quotes or a comment, is not believed: the
// server that removes such fields may read it in another way.
func claims(field, authserv string) bool {
	field = strings.TrimLeft(field, " \t\r\n")
	if len(field) < len(authserv) || !strings.EqualFold(field[:len(authserv)], authserv) {
		return false
	}

	rest := field[len(authserv):]

	return rest == "" || strings.IndexByte(" \t\r\n;", rest[0]) >= 0
}

// dmarcPass reports whether the server authserv found that the message
// passes DMARC for domain, and nothing else about DMARC.
func dmarcPass(fields []string, authserv, domain string) bool {
	pass := false

	for _, f := range fields {
		if !claims(f, authserv) {
			continue
		}

		for _, p := range splitResults(f)[1:] {
			words := strings.Fields(p)
			if len(words) == 0 {
				continue
			}

			method, result, _ := strings.Cut(strings.ToLower(words[0]), "=")
			if name, _, _ := strings.Cut(method, "/"); name != "dmarc" {
				continue
			}

			if result != "pass" || !slices.ContainsFunc(words[1:], func(w string) bool {
				return strings.EqualFold(w, "header.from="+domain)
			}) {
				return false
			}

			pass = true
		}
	}

	return pass
}

// splitResults splits the value of an Authentication-Results field at
// its semicolons. Comments are dropped, quoted strings lose their
// quotes, and the characters in them that have a meaning outside turn
// into "_": a reason somebody else wrote must not read as a result.
func splitResults(v string) []string {
	var (
		out []string
		b   strings.Builder
	)

	for i := 0; i < len(v); {
		switch c := v[i]; c {
		case '(':
			i = skipComment(v, i)

			b.WriteByte(' ')
		case '"':
			i = readQuoted(&b, v, i)
		case ';':
			out = append(out, b.String())
			b.Reset()

			i++
		default:
			b.WriteByte(c)

			i++
		}
	}

	return append(out, b.String())
}

// skipComment returns where the comment that begins at i ends. Comments
// nest.
func skipComment(v string, i int) int {
	for depth := 0; i < len(v); i++ {
		switch v[i] {
		case '\\':
			i++
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}

	return len(v)
}

// readQuoted writes the quoted string that begins at i to b and returns
// where it ends.
func readQuoted(b *strings.Builder, v string, i int) int {
	for i++; i < len(v); i++ {
		switch c := v[i]; {
		case c == '"':
			return i + 1
		case c == '\\':
			i++

			b.WriteByte('_')
		case strings.IndexByte(" \t\r\n;=()", c) >= 0:
			b.WriteByte('_')
		default:
			b.WriteByte(c)
		}
	}

	return len(v)
}
