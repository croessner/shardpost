package sieve

import "testing"

func TestDKIM2Removed(t *testing.T) {
	const (
		plain = "From: a@example.org\r\n\r\nbody\r\n"
		sig   = "DKIM2-Signature: i=1\r\n"
		inst  = "message-instance : m=1\r\n"
	)

	for _, test := range []struct {
		name, received, sent string
		want                 bool
	}{
		{"never", plain, plain, false},
		{"kept", sig + plain, "X-New: 1\r\n" + sig + plain, false},
		{"signature removed", sig + plain, plain, true},
		{"instance removed", inst + plain, plain, true},
		{"after a broken line", "broken\r\n" + sig + plain, plain, true},
		{"bare LF", "DKIM2-Signature: i=1\nFrom: a@example.org\n\nbody\n", plain, true},
		{"body text only", plain + sig, plain, false},
		{"moved to the body", sig + plain, plain + sig, true},
		{"folded value", "Subject: x\r\n DKIM2-Signature: no field\r\n\r\n", plain, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := DKIM2Removed([]byte(test.received), []byte(test.sent)); got != test.want {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
}
