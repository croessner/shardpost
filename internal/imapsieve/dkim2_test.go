package imapsieve

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"shardpost/internal/config"
	"shardpost/internal/memstore"
)

// TestRedirectDKIM2RemovedInIMAPSieve: a redirect whose DKIM2 fields the
// script removed is not sent; one that kept them is.
func TestRedirectDKIM2RemovedInIMAPSieve(t *testing.T) {
	const owner = "owner@example.org"

	for _, tc := range []struct {
		name, edit string
		sent       int
	}{
		{"removed", `deleteheader "DKIM2-Signature";`, 0},
		{"kept", `addheader "X-Note" "1";`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := memstore.New()
			u, _ := s.User(owner)
			_ = u.CreateMailbox("INBOX", nil)

			m, err := u.Deliver("INBOX", []byte("DKIM2-Signature: i=1\r\nSubject: example\r\n\r\nbody"), nil, time.Now())
			if err != nil {
				t.Fatal(err)
			}

			_ = u.PutScript("events", `require ["imapsieve", "editheader", "copy"]; `+tc.edit+` redirect :copy "watch@example.net";`)
			name := "events"
			_ = u.SetMetadata("INBOX", "", map[string]*string{"/shared/imapsieve/script": &name})
			info, _ := u.Info("INBOX")

			sender := &recordingSender{}
			e := New(config.IMAPSieve{Enabled: true, UserScripts: true, TimeoutMS: 2000, MaxParallel: 1}, s, slog.New(slog.NewTextHandler(io.Discard, nil)))
			e.Sender = sender

			e.Handle(context.Background(), Event{Operation: "APPEND", Actor: owner, Owner: owner, Mailbox: "INBOX", MailboxID: info.ID, Message: *m})

			if len(sender.sent) != tc.sent {
				t.Fatalf("%d redirects sent, want %d", len(sender.sent), tc.sent)
			}
		})
	}
}
