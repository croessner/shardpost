package delivery

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"shardpost/internal/outbound"
)

func TestRedirectLoopGuardPreservesMessage(t *testing.T) {
	// A deliberately unreachable relay makes an attempted send fail the test.
	r := &run{
		svc: &Service{Relay: &outbound.Relay{Addr: "127.0.0.1:1"}},
		req: Request{Account: "me@example.org", Rcpt: "alias@example.org"},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	for _, header := range []string{
		"X-Sieve-Redirected-From: <me@example.org>\r\n",
		"X-Sieve-Redirected-From: other@example.org\r\nX-Sieve-Redirected-From: ME@example.org\r\n",
		"X-Sieve-Redirected-From: alias@example.org\r\n",
		strings.Repeat("Received: test\r\n", 26),
	} {
		raw := []byte(header + "From: sender@example.org\r\nTo: me@example.org\r\n\r\noriginal")
		before := string(raw)

		sent, err := r.redirect(context.Background(), raw, []string{"target@example.org"})
		if err != nil || sent || string(raw) != before {
			t.Fatalf("loop guard: sent=%v err=%v", sent, err)
		}
	}
}

// TestRedirectDKIM2Removed keeps a message whose DKIM2 fields the script
// removed; the send is attempted (and fails) for one that kept them.
func TestRedirectDKIM2Removed(t *testing.T) {
	const plain = "From: sender@example.org\r\n\r\noriginal"

	signed := "DKIM2-Signature: i=1\r\n" + plain
	r := &run{
		svc: &Service{Relay: &outbound.Relay{Addr: "127.0.0.1:1"}},
		req: Request{Account: "me@example.org", Rcpt: "me@example.org", Raw: []byte(signed)},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	if sent, err := r.redirect(context.Background(), []byte(plain), []string{"target@example.org"}); err != nil || sent {
		t.Fatalf("removed: sent=%v err=%v", sent, err)
	}

	if _, err := r.redirect(context.Background(), []byte(signed), []string{"target@example.org"}); err == nil {
		t.Fatal("kept: no send attempted")
	}
}
