package main

import (
	"testing"
	"time"

	"shardpost/internal/config"
	"shardpost/internal/jmap"
)

// TestLongestConversation: the defaults (30 s steps, 50 MiB) stay below
// the default sending timeout of an hour, and the bound grows with the
// size.
func TestLongestConversation(t *testing.T) {
	if got := longestConversation(30*time.Second, 50<<20); got != 1100*time.Second {
		t.Fatalf("defaults: %v", got)
	}

	if longestConversation(30*time.Second, 1<<30) <= time.Hour {
		t.Fatal("a 1 GiB message fits an hour")
	}
}

// TestJMAPQuotaWarnings: the warnLimit is the lowest warning on the way
// up, per resource; warnings on the way down do not count.
func TestJMAPQuotaWarnings(t *testing.T) {
	got := jmapQuota(config.Quota{Warnings: []config.QuotaWarning{
		{Name: "a", Resource: "storage", Percent: 95, Direction: "over"},
		{Name: "b", Resource: "storage", Percent: 80},
		{Name: "c", Resource: "storage", Percent: 50, Direction: "under"},
		{Name: "d", Resource: "messages", Percent: 90, Direction: "over"},
	}})

	if got.StorageWarnPercent != 80 || got.MessagesWarnPercent != 90 {
		t.Errorf("warnings %+v", got)
	}
}

// TestCheckAccountIDs: the account id settings that contradict each other,
// and those no backend can serve, end the start.
func TestCheckAccountIDs(t *testing.T) {
	for _, c := range []struct {
		backend, id, attribute string
		want                   jmap.AccountIDSource
		ok                     bool
	}{
		{"static", "", "", jmap.AccountIDSource{}, true},
		{"static", "account", " ", jmap.AccountIDSource{}, true},
		{"static", "unique_user_id", "", jmap.AccountIDSource{Unique: true}, false},
		{"static", "", "uid", jmap.AccountIDSource{Attribute: "uid"}, false},
		{"nauthilus", "account", "uid", jmap.AccountIDSource{Attribute: "uid"}, false},
		{"nauthilus", "", "uid", jmap.AccountIDSource{Attribute: "uid"}, true},
		{"nauthilus", "unique_user_id", "", jmap.AccountIDSource{Unique: true}, true},
		{"nauthilus", "unique_user_id", "uid", jmap.AccountIDSource{Unique: true, Attribute: "uid"}, true},
	} {
		settings := &config.Config{}
		settings.Server.AuthBackend, settings.JMAP.AccountID, settings.JMAP.AccountIDAttribute = c.backend, c.id, c.attribute

		if err := checkAccountIDs(settings); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}

		if got := accountIDSource(settings.JMAP); got != c.want {
			t.Errorf("%+v: %+v", c, got)
		}
	}
}
