package delivery

import (
	"context"
	"strings"
	"testing"
)

// calendarLog records what the calendar service is told.
type calendarLog []string

func (c *calendarLog) Delivered(account string, raw []byte, wanted func() bool) {
	if wanted() {
		*c = append(*c, account+" "+string(raw))
	}
}

// TestCalendar: the calendar service gets what lies in a mailbox of the
// person, as it arrived.
func TestCalendar(t *testing.T) {
	for _, c := range []struct {
		name, script string
		want         bool
	}{
		{"inbox", "", true},
		{"filed", `require ["fileinto", "mailbox"]; fileinto :create "Meetings";`, true},
		{"edited", `require "editheader"; addheader "From" "boss@example.org";`, true},
		{"junk and inbox", `require "fileinto"; fileinto "Spam"; keep;`, true},
		{"junk", `require "fileinto"; fileinto "Spam";`, false},
		{"discarded", `discard;`, false},
	} {
		svc, store := testService(t, c.script)
		log := &calendarLog{}
		svc.Calendar = log

		u, _ := store.User(account)
		if err := u.CreateMailbox("Spam", []string{`\Junk`}); err != nil {
			t.Fatal(err)
		}

		if _, err := svc.Deliver(context.Background(), request(message)); err != nil {
			t.Fatal(c.name, err)
		}

		if got := len(*log) == 1; got != c.want {
			t.Errorf("%s: %q", c.name, *log)
		}

		if c.want && (!strings.HasPrefix((*log)[0], account+" ") || strings.Contains((*log)[0], "boss@")) {
			t.Errorf("%s: %q", c.name, *log)
		}
	}
}
