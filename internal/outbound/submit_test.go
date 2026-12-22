package outbound

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"strings"
	"testing"
)

// fakeSubmission is a relay that offers XCLIENT, refuses recipients at
// "bad." domains and records the session.
func fakeSubmission(t *testing.T, offerXClient bool) (string, chan string) {
	t.Helper()

	ehlo := "250-fake\r\n250 8BITMIME\r\n"
	if offerXClient {
		ehlo = "250-fake\r\n250-XCLIENT NAME ADDR LOGIN\r\n250 8BITMIME\r\n"
	}

	return fakeRelay(t, ehlo)
}

// fakeRelay is fakeSubmission with the given EHLO reply; it takes any
// AUTH PLAIN.
func fakeRelay(t *testing.T, ehlo string) (string, chan string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	got := make(chan string, 1)

	go func() {
		defer func() { _ = ln.Close() }()

		c, err := ln.Accept()
		if err != nil {
			return
		}

		defer func() { _ = c.Close() }()

		serveSubmission(c, ehlo, got)
	}()

	return ln.Addr().String(), got
}

func serveSubmission(c net.Conn, ehlo string, got chan<- string) {
	r := bufio.NewReader(c)

	var log strings.Builder

	defer func() { got <- log.String() }()

	reply(c, "220 fake ESMTP\r\n")

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}

		log.WriteString(line)

		cmd := strings.ToUpper(strings.TrimSpace(line))
		if answer := submissionReply(cmd, ehlo); answer != "" {
			reply(c, answer)

			continue
		}

		switch cmd {
		case "DATA":
			reply(c, "354 go\r\n")

			if !readData(r, &log) {
				return
			}

			reply(c, "250 2.0.0 queued as ABC\r\n")
		case "RSET":
			reply(c, "250 ok\r\n")
		case "QUIT":
			reply(c, "221 bye\r\n")

			return
		default:
			reply(c, "500 what\r\n")
		}
	}
}

// submissionReply is the fake relay's answer to the commands that need
// no more than one ("" for the others).
func submissionReply(cmd, ehlo string) string {
	switch {
	case strings.HasPrefix(cmd, "EHLO"):
		return ehlo
	case strings.HasPrefix(cmd, "AUTH PLAIN"):
		return "235 2.7.0 ok\r\n"
	case strings.HasPrefix(cmd, "XCLIENT"):
		return "220 fake ESMTP again\r\n"
	case strings.HasPrefix(cmd, "MAIL"):
		return "250 2.1.0 ok\r\n"
	case strings.HasPrefix(cmd, "RCPT") && strings.Contains(cmd, "@BAD."):
		return "553-5.7.1 <x@bad.example>: Sender address rejected:\r\n553 5.7.1 not owned by user\r\n"
	case strings.HasPrefix(cmd, "RCPT"):
		return "250 2.1.5 ok\r\n"
	}

	return ""
}

// TestSubmitWithXClient: the user is named with XCLIENT, the session is
// greeted anew, and the message goes through.
func TestSubmitWithXClient(t *testing.T) {
	addr, got := fakeSubmission(t, true)

	r := &Relay{Addr: addr, HELO: "shardpost.test"}

	rep, err := r.Submit(context.Background(), &XClient{Login: "user+tag@example.org", Addr: "2001:db8::1"},
		"user@example.org", []string{"a@example.org"}, []byte("Subject: x\r\n\r\nhi\r\n"))
	if err != nil || !rep.Accepted() || !strings.Contains(rep.Final.Message, "queued as ABC") {
		t.Fatalf("submit: %v %+v", err, rep)
	}

	log := <-got
	for _, want := range []string{"XCLIENT LOGIN=user+2Btag@example.org ADDR=IPV6:2001:db8::1", "MAIL FROM:<user@example.org>",
		"RCPT TO:<a@example.org>", "hi\r\n.\r\n"} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q in %q", want, log)
		}
	}

	if strings.Count(log, "EHLO") != 2 {
		t.Errorf("EHLO was not sent again after XCLIENT: %q", log)
	}
}

// TestSubmitRefusedRecipient: a refused recipient ends the transaction
// before DATA and is reported with its reply.
func TestSubmitRefusedRecipient(t *testing.T) {
	addr, got := fakeSubmission(t, true)

	rep, err := (&Relay{Addr: addr}).Submit(context.Background(), &XClient{Login: "u"}, "u@example.org",
		[]string{"ok@example.org", "x@bad.example"}, []byte("Subject: x\r\n\r\nhi\r\n"))
	if err != nil {
		t.Fatal(err)
	}

	if rep.Accepted() || rep.Stage != "RCPT" || rep.Refused["x@bad.example"].Code != 553 {
		t.Fatalf("report %+v", rep)
	}

	if s := rep.Refused["x@bad.example"].String(); !strings.HasPrefix(s, "553 5.7.1 <x@bad.example>: Sender address rejected:") {
		t.Errorf("reply %q", s)
	}

	if log := <-got; strings.Contains(log, "DATA") {
		t.Errorf("DATA was sent after a refusal: %q", log)
	}
}

// TestSubmitNeedsXClient: a relay that does not offer XCLIENT to this
// host is not used as an open door.
func TestSubmitNeedsXClient(t *testing.T) {
	addr, _ := fakeSubmission(t, false)

	_, err := (&Relay{Addr: addr}).Submit(context.Background(), &XClient{Login: "u"}, "u@example.org",
		[]string{"a@example.org"}, []byte("x"))
	if err != ErrNoXClient {
		t.Fatalf("got %v, want ErrNoXClient", err)
	}
}

// switchpostEHLO is a relay that takes no XCLIENT LOGIN but lets a
// service account act for its users.
const switchpostEHLO = "250-fake\r\n250-AUTH PLAIN\r\n250-XCLIENT NAME ADDR PORT\r\n250 8BITMIME\r\n"

// TestSubmitDelegated: with Delegate the user is the PLAIN authorization
// identity of the service account's login, sent after XCLIENT ADDR and
// the new greeting; XCLIENT never carries LOGIN.
func TestSubmitDelegated(t *testing.T) {
	addr, got := fakeRelay(t, switchpostEHLO)

	r := &Relay{Addr: addr, HELO: "shardpost.test", User: "svc-shardpost", Password: "secret", Delegate: true}

	rep, err := r.Submit(context.Background(), &XClient{Login: "user@example.org", Addr: "192.0.2.7"},
		"user@example.org", []string{"a@example.org"}, []byte("Subject: x\r\n\r\nhi\r\n"))
	if err != nil || !rep.Accepted() {
		t.Fatalf("submit: %v %+v", err, rep)
	}

	log := <-got
	plain := "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("user@example.org\x00svc-shardpost\x00secret"))

	x, a, m := strings.Index(log, "XCLIENT ADDR=192.0.2.7\r\n"), strings.Index(log, plain), strings.Index(log, "MAIL FROM:")
	if x < 0 || a < x || m < a || strings.Contains(log, "LOGIN=") || strings.Count(log, "EHLO") != 2 {
		t.Fatalf("session %q", log)
	}
}

// TestSubmitDelegatedWithoutAddr: without a client address the
// delegated login needs no XCLIENT.
func TestSubmitDelegatedWithoutAddr(t *testing.T) {
	addr, got := fakeRelay(t, "250-fake\r\n250 AUTH PLAIN\r\n")

	r := &Relay{Addr: addr, User: "svc-shardpost", Password: "secret", Delegate: true}

	rep, err := r.Submit(context.Background(), &XClient{Login: "user@example.org"}, "user@example.org",
		[]string{"a@example.org"}, []byte("x\r\n"))
	if err != nil || !rep.Accepted() {
		t.Fatalf("submit: %v %+v", err, rep)
	}

	log := <-got
	plain := "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("user@example.org\x00svc-shardpost\x00secret"))

	if !strings.Contains(log, plain) || strings.Contains(log, "XCLIENT") {
		t.Fatalf("session %q", log)
	}
}

// TestSubmitDelegatedDropsAddr: with NoClientAddr a submission that
// carries an address, such as one queued before the setting changed, is
// sent without XCLIENT.
func TestSubmitDelegatedDropsAddr(t *testing.T) {
	addr, got := fakeRelay(t, "250-fake\r\n250 AUTH PLAIN\r\n")

	r := &Relay{Addr: addr, User: "svc-shardpost", Password: "secret", Delegate: true, NoClientAddr: true}
	as := &XClient{Login: "user@example.org", Addr: "192.0.2.7"}

	rep, err := r.Submit(context.Background(), as, "user@example.org", []string{"a@example.org"}, []byte("x\r\n"))
	if err != nil || !rep.Accepted() {
		t.Fatalf("submit: %v %+v", err, rep)
	}

	if log := <-got; strings.Contains(log, "XCLIENT") || as.Addr != "192.0.2.7" {
		t.Fatalf("session %q, caller's address %q", log, as.Addr)
	}
}

// TestSubmitDelegatedNeedsAddr: a relay that does not offer XCLIENT
// ADDR is refused when a client address is to be passed, even if it
// offers LOGIN.
func TestSubmitDelegatedNeedsAddr(t *testing.T) {
	addr, _ := fakeRelay(t, "250-fake\r\n250-AUTH PLAIN\r\n250 XCLIENT LOGIN\r\n")

	r := &Relay{Addr: addr, User: "svc", Password: "pw", Delegate: true}

	_, err := r.Submit(context.Background(), &XClient{Login: "u@example.org", Addr: "192.0.2.7"}, "u@example.org",
		[]string{"a@example.org"}, []byte("x"))
	if !errors.Is(err, ErrNoXClient) {
		t.Fatalf("got %v, want ErrNoXClient", err)
	}
}

// TestSubmitDelegatedRefused: the relay's refusal of the delegated login
// is a report at stage AUTH, permanent or temporary as the relay says.
func TestSubmitDelegatedRefused(t *testing.T) {
	for _, tc := range []struct {
		ehlo, auth string
		temporary  bool
	}{
		{switchpostEHLO, "535 5.7.8 not allowed", false},
		{"250-fake\r\n250 AUTH PLAIN\r\n", "454 4.7.0 try later", true},
	} {
		addr, got := fakeAuthRelay(t, tc.ehlo, tc.auth)

		r := &Relay{Addr: addr, User: "svc", Password: "pw", Delegate: true}
		as := &XClient{Login: "u@example.org"}

		if strings.Contains(tc.ehlo, "XCLIENT") {
			as.Addr = "192.0.2.7"
		}

		rep, err := r.Submit(context.Background(), as, "u@example.org", []string{"a@example.org"}, []byte("x"))
		if err != nil || rep.Stage != "AUTH" || rep.Accepted() || rep.Temporary() != tc.temporary || rep.Final.Code/100 != int(tc.auth[0]-'0') {
			t.Fatalf("%s: %v %+v", tc.auth, err, rep)
		}

		if log := <-got; strings.Contains(log, "MAIL") {
			t.Errorf("MAIL after a refused login: %q", log)
		}
	}
}

// TestSubmitDelegatedNeedsUser: a delegated relay never sends as the
// service account itself.
func TestSubmitDelegatedNeedsUser(t *testing.T) {
	r := &Relay{Addr: "127.0.0.1:1", User: "svc", Password: "pw", Delegate: true}

	for _, as := range []*XClient{nil, {Addr: "192.0.2.7"}} {
		if _, err := r.Submit(context.Background(), as, "u@example.org", []string{"a@example.org"}, []byte("x")); !errors.Is(err, ErrNoIdentity) {
			t.Fatalf("%+v: %v", as, err)
		}
	}
}

// fakeAuthRelay is a relay that answers AUTH with auth and records the
// session until QUIT or the connection ends.
func fakeAuthRelay(t *testing.T, ehlo, auth string) (string, chan string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	got := make(chan string, 1)

	go func() {
		defer func() { _ = ln.Close() }()

		c, err := ln.Accept()
		if err != nil {
			return
		}

		defer func() { _ = c.Close() }()

		r := bufio.NewReader(c)

		var log strings.Builder

		defer func() { got <- log.String() }()

		reply(c, "220 fake ESMTP\r\n")

		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}

			log.WriteString(line)

			cmd := strings.ToUpper(strings.TrimSpace(line))

			switch {
			case strings.HasPrefix(cmd, "AUTH"):
				reply(c, auth+"\r\n")
			case cmd == "*": // net/smtp cancels a refused exchange
				reply(c, "501 5.7.0 cancelled\r\n")
			case strings.HasPrefix(cmd, "QUIT"):
				reply(c, "221 bye\r\n")

				return
			default:
				reply(c, submissionReply(cmd, ehlo))
			}
		}
	}()

	return ln.Addr().String(), got
}
