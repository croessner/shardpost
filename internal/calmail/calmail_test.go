package calmail

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"shardpost/internal/memstore"
	"shardpost/internal/model"
)

const event = "BEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:u1\r\nSUMMARY:Caf\xc3\xa9\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

// invitation is a message with the given header fields and a calendar
// part beside its text.
func invitation(fields, contentType, body string) []byte {
	return []byte(fields + "Message-ID: <m1@example.org>\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=a\r\n\r\n--a\r\nContent-Type: multipart/alternative; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\ntext\r\n--b\r\nContent-Type: " + contentType + "\r\n\r\n" + body + "\r\n--b--\r\n--a--\r\n")
}

func TestExtract(t *testing.T) {
	const from = "From: Ann <ann@example.org>\r\n"

	m := Extract(invitation(from, "text/calendar; charset=utf-8; method=REQUEST", event), "")
	if m == nil || m.From != "ann@example.org" || m.MessageID != "m1@example.org" || m.Authenticated || !strings.Contains(m.Calendar, "SUMMARY:Café") {
		t.Fatalf("%+v", m)
	}

	m = Extract(invitation(from, "text/calendar; charset=iso-8859-1; method=REPLY\r\nContent-Transfer-Encoding: quoted-printable", "METHOD:REPLY=0D=0ASUMMARY:Caf=E9"), "")
	if m == nil || m.Calendar != "METHOD:REPLY\r\nSUMMARY:Café" {
		t.Fatalf("%+v", m)
	}

	if m := Extract(invitation(from, "text/calendar", event), ""); m == nil {
		t.Error("the method in the calendar alone does not count")
	}
}

func TestExtractNothing(t *testing.T) {
	const from = "From: Ann <ann@example.org>\r\n"

	for name, raw := range map[string][]byte{
		"no calendar":     []byte(from + "\r\ntext\r\n"),
		"no method":       invitation(from, "text/calendar", "BEGIN:VCALENDAR\r\nEND:VCALENDAR"),
		"attached":        invitation(from, "message/rfc822", from+"Content-Type: text/calendar; method=REQUEST\r\n\r\n"+event),
		"broken encoding": invitation(from, "text/calendar; method=REQUEST\r\nContent-Transfer-Encoding: base64", "a"),
	} {
		if m := Extract(raw, ""); m != nil {
			t.Errorf("%s: %+v", name, m)
		}
	}

	for _, fields := range []string{"", from + from, "From: ann@example.org, bob@example.org\r\n"} {
		m := Extract(invitation("Authentication-Results: mx.example.net; dmarc=pass header.from=example.org\r\n"+fields,
			"text/calendar; method=REQUEST", event), "mx.example.net")
		if m == nil || m.From != "" || m.Authenticated {
			t.Errorf("%q: %+v", fields, m)
		}
	}
}

func TestAuthenticated(t *testing.T) {
	for _, c := range []struct {
		results []string
		want    bool
	}{
		{nil, false},
		{[]string{"mx.example.net; dmarc=pass (p=reject; sp=none) header.from=Example.org"}, true},
		{[]string{"MX.example.net 1; spf=fail smtp.mailfrom=x.example;\r\n dmarc=pass header.from=example.org"}, true},
		{[]string{"mx.example.net; spf=pass smtp.mailfrom=example.org", "mx.example.net; dmarc=pass header.from=example.org"}, true},
		// Another server, another domain, another method or result.
		{[]string{"evil.example; dmarc=pass header.from=example.org"}, false},
		{[]string{"mx.example.net; dmarc=pass header.from=evil.example"}, false},
		{[]string{"mx.example.net; dmarc=pass"}, false},
		{[]string{"mx.example.net; dkim=pass header.d=example.org"}, false},
		{[]string{"mx.example.net; dmarc=fail header.from=example.org"}, false},
		{[]string{"mx.example.net; dmarc=pass header.from=example.org", "mx.example.net; dmarc=fail header.from=example.org"}, false},
		{[]string{"mx.example.net; none"}, false},
		// Names that another reader may not take for this one.
		{[]string{`mx.exa"mple.net"; dmarc=pass header.from=example.org`}, false},
		{[]string{`"mx.example.net"; dmarc=pass header.from=example.org`}, false},
		{[]string{`(x) mx.example.net; dmarc=pass header.from=example.org`}, false},
		{[]string{`mx.example.network; dmarc=pass header.from=example.org`}, false},
		// Text of the sender inside a comment or a quoted string.
		{[]string{`mx.example.net; spf=fail reason="; dmarc=pass header.from=example.org"`}, false},
		{[]string{`mx.example.net; spf=fail (; dmarc=pass header.from=example.org)`}, false},
		{[]string{`mx.example.net; spf=fail (\); dmarc=pass header.from=example.org)`}, false},
		{[]string{`mx.example.net; spf=fail reason="\"; dmarc=pass header.from=example.org"`}, false},
	} {
		if got := dmarcPass(c.results, "mx.example.net", "example.org"); got != c.want {
			t.Errorf("%q: %v", c.results, got)
		}
	}
}

// TestHeaderOtherwise believes nothing where a mail server may have seen
// the end of the header before the fields that count.
func TestHeaderOtherwise(t *testing.T) {
	const fields = "Authentication-Results: mx.example.net;\r\n dmarc=pass header.from=example.org\r\nFrom: ann@example.org\r\n"

	for before, want := range map[string]bool{"": true, "Subject: x\r\n": true, "Subject: x\r\n: nothing\r\n": false, " folded: x\r\n": false} {
		m := Extract(invitation(before+fields, "text/calendar; method=REQUEST", event), "mx.example.net")
		if (m != nil && m.Authenticated) != want {
			t.Errorf("%q: %+v", before, m)
		}
	}

	m := Extract(invitation("Authentication-Results: mx.example.net; dmarc=pass header.from=example.org\r\nFrom: \"ann@example.com \"@example.org\r\n",
		"text/calendar; method=REQUEST", event), "mx.example.net")
	if m == nil || m.From != "" || m.Authenticated {
		t.Errorf("an address that needs quotes: %+v", m)
	}
}

// server is a calendar server that answers with what the test sets.
type server struct {
	mu     sync.Mutex
	err    error
	got    []Message
	called chan struct{}
}

func (s *server) Deliver(_ context.Context, m *Message) (Outcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.got = append(s.got, *m)
	if s.called != nil {
		s.called <- struct{}{}
	}

	return Outcome{Result: "entered"}, s.err
}

func (s *server) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.got)
}

func newService(t *testing.T, o Options) (*Service, *memstore.AdminKV) {
	t.Helper()

	kv := memstore.NewAdminKV()
	o.KV = kv

	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}

	return s, kv
}

// left is the number of records and of queue entries.
func left(t *testing.T, s *Service, kv *memstore.AdminKV) (records, entries int) {
	t.Helper()

	keys, err := kv.Keys()
	if err != nil {
		t.Fatal(err)
	}

	for _, k := range keys {
		if strings.HasPrefix(k, recordPrefix) {
			records++
		}
	}

	es, err := s.q.DueAfter(time.Now().Add(1000*time.Hour), "", 1000)
	if err != nil {
		t.Fatal(err)
	}

	return records, len(es)
}

func wantLeft(t *testing.T, s *Service, kv *memstore.AdminKV, n int) {
	t.Helper()

	if r, e := left(t, s, kv); r != n || e != n {
		t.Fatalf("%d records and %d entries, not %d", r, e, n)
	}
}

func never() bool { return false }

func always() bool { return true }

func TestQueue(t *testing.T) {
	now := time.Now()
	srv := &server{err: errors.New("down")}
	s, kv := newService(t, Options{Server: srv, Authserv: "mx.example.net", RetryFor: time.Hour, Now: func() time.Time { return now }})
	raw := invitation("Authentication-Results: mx.example.net; dmarc=pass header.from=example.org\r\nFrom: ann@example.org\r\n",
		"text/calendar; method=REQUEST", event)

	s.Delivered("bob/x@example.org", []byte("From: ann@example.org\r\n\r\ntext\r\n"), always)
	s.Delivered("bob/x@example.org", raw, never)
	wantLeft(t, s, kv, 0)

	s.Delivered("bob/x@example.org", raw, always)
	wantLeft(t, s, kv, 1)

	// Down: tried again, not at once.
	s.round(t.Context(), never)
	s.round(t.Context(), never)
	wantLeft(t, s, kv, 1)

	if srv.count() != 1 {
		t.Fatalf("%d attempts", srv.count())
	}

	now = now.Add(firstRetry)
	srv.err = nil

	s.round(t.Context(), never)
	wantLeft(t, s, kv, 0)

	if m := srv.got[1]; srv.count() != 2 || m.Account != "bob/x@example.org" || !m.Authenticated || m.From != "ann@example.org" {
		t.Fatalf("%+v", srv.got)
	}

	// A final refusal is not repeated.
	srv.err = &RefusedError{Status: 400}

	s.Delivered("bob", raw, always)
	s.round(t.Context(), never)
	wantLeft(t, s, kv, 0)

	// Given up when the time is over.
	srv.err = errors.New("down")

	s.Delivered("bob", raw, always)

	for range 3 {
		s.round(t.Context(), never)

		now = now.Add(time.Hour)
	}

	wantLeft(t, s, kv, 0)

	// Purging one account leaves the others.
	s.Delivered("bob", raw, always)
	s.Delivered("bob", raw, always)
	s.Delivered("ann", raw, always)

	if n, err := s.PurgeAccount("bob"); n != 2 || err != nil {
		t.Fatal(n, err)
	}

	wantLeft(t, s, kv, 1)
}

// TestLostLease: a worker that lost its lease during an attempt leaves
// neither a second entry nor a message that nobody finds.
func TestLostLease(t *testing.T) {
	now := time.Now()
	srv := &server{err: errors.New("down")}
	s, kv := newService(t, Options{Server: srv, Now: func() time.Time { return now }})
	raw := invitation("", "text/calendar; method=REQUEST", event)

	due := func() model.DueEntry {
		t.Helper()

		es, err := s.q.DueAfter(now.Add(1000*time.Hour), "", 10)
		if err != nil || len(es) != 1 {
			t.Fatal(es, err)
		}

		return es[0]
	}

	// Both try it, one after the other here, and both put it off.
	s.Delivered("bob", raw, always)

	e := due()
	s.handle(t.Context(), e)

	first := due()
	now = now.Add(time.Second)

	if err := s.postpone(e, model.DueKey{Due: now.Add(time.Minute), Gen: 1}); err != nil {
		t.Fatal(err)
	}

	if got := due(); !model.SameDueKey(got.DueKey, first.DueKey) {
		t.Fatalf("moved to %v from %v", got, first)
	}

	// One stops after the record: the entry follows it without an attempt.
	if err := s.q.Move(e.ID, []model.DueKey{first.DueKey}, &e.DueKey); err != nil {
		t.Fatal(err)
	}

	n := srv.count()

	s.round(t.Context(), never)

	if got := due(); !model.SameDueKey(got.DueKey, first.DueKey) || srv.count() != n {
		t.Fatalf("%v, %d attempts", got, srv.count()-n)
	}

	// The other one succeeded in the meantime.
	if err := s.o.KV.Update(recordKey(e.ID), func([]byte) ([]byte, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}

	if err := s.postpone(first, model.DueKey{Due: now, Gen: 2}); err != nil {
		t.Fatal(err)
	}

	wantLeft(t, s, kv, 0)
}

func TestQueueBounds(t *testing.T) {
	now := time.Now()
	srv := &server{}
	s, kv := newService(t, Options{Server: srv, MaxBytes: 20, Now: func() time.Time { return now }})

	s.Delivered("bob", invitation("", "text/calendar; method=REQUEST", event), always)
	wantLeft(t, s, kv, 0)

	// An entry without a record is left to its writer first.
	if err := s.q.Move("bob/x", nil, &model.DueKey{Due: now}); err != nil {
		t.Fatal(err)
	}

	s.round(t.Context(), never)

	if _, e := left(t, s, kv); e != 1 {
		t.Fatal("the entry of a writer was removed")
	}

	now = now.Add(model.DueQueueGrace)

	s.round(t.Context(), never)
	wantLeft(t, s, kv, 0)

	if srv.count() != 0 {
		t.Fatal(srv.got)
	}

	if backoff(0) != firstRetry || backoff(2) != 4*firstRetry || backoff(1<<40) != maxRetry {
		t.Error("backoff")
	}
}

// TestRun: a queued message wakes the worker, and a stop ends it.
func TestRun(t *testing.T) {
	srv := &server{called: make(chan struct{}, 1)}
	s, kv := newService(t, Options{Server: srv})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() { defer close(done); s.Run(ctx) }()

	time.Sleep(50 * time.Millisecond)
	s.Delivered("bob", invitation("", "text/calendar; method=REQUEST", event), always)

	select {
	case <-srv.called:
	case <-time.After(5 * time.Second):
		t.Fatal("not handed over")
	}

	cancel()
	<-done
	wantLeft(t, s, kv, 0)
}

func TestClient(t *testing.T) {
	status, answer := 200, `{"result":"ignored","reason":"stale"}`
	m := &Message{Account: "bob", From: "ann@example.org", Calendar: event, Received: time.Now()}

	var got map[string]any

	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		got["auth"] = r.Header.Get("Authorization")

		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer h.Close()

	c, err := NewClient(h.URL, "token", "", time.Second)
	if err != nil {
		t.Fatal(err)
	}

	out, err := c.Deliver(t.Context(), m)
	if err != nil || out != (Outcome{Result: "ignored", Reason: "stale"}) {
		t.Fatal(out, err)
	}

	if got["auth"] != "Bearer token" || got["account"] != "bob" || got["calendar"] != event || got["received"] != nil || len(got) != 4 {
		t.Errorf("%v", got)
	}

	// A final answer is a refusal; everything else is tried again.
	for s, final := range map[int]bool{302: false, 401: false, 403: false, 404: false, 429: false, 500: false, 503: false, 400: true, 413: true, 422: true} {
		status = s

		_, err := c.Deliver(t.Context(), m)
		if _, refused := errors.AsType[*RefusedError](err); err == nil || refused != final {
			t.Errorf("%d: %v", s, err)
		}
	}
}

// TestClientAnswer: an answer that is no outcome counts as none.
func TestClientAnswer(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }))
	defer h.Close()

	c, err := NewClient(h.URL, "token", "", time.Second)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.Deliver(t.Context(), &Message{Account: "bob", Calendar: event}); err == nil {
		t.Error("an answer that is no outcome is taken for one")
	}
}

func TestClientTLS(t *testing.T) {
	if _, err := NewClient("https://calendar.example.org/", "token", t.TempDir()+"/none", time.Second); err == nil {
		t.Error("a missing file of authorities is ignored")
	}
}
