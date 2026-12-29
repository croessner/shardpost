package config

import "testing"

func TestCheckCalendar(t *testing.T) {
	for _, c := range []struct {
		cal  Calendar
		kv   string
		want bool
	}{
		{Calendar{}, "off", true},
		{Calendar{URL: "https://calendar.example.org/v1/tenants/main/messages", Token: "t"}, "read", true},
		{Calendar{URL: "http://127.0.0.1:8444/v1/tenants/main/messages", Token: "t"}, "write", true},
		{Calendar{URL: "http://[::1]:8444/x", Token: "t"}, "write", true},
		{Calendar{URL: "http://calendar.example.org/x", Token: "t"}, "read", false},
		{Calendar{URL: "https://user:secret@calendar.example.org/x", Token: "t"}, "read", false},
		{Calendar{URL: "/v1", Token: "t"}, "read", false},
		{Calendar{URL: "https://calendar.example.org/x"}, "read", false},
		{Calendar{URL: "https://calendar.example.org/x", Token: "t"}, "off", false},
	} {
		cfg := &Config{Calendar: c.cal}
		cfg.Admin.KVIndex = c.kv

		if err := cfg.checkCalendar(); (err == nil) != c.want {
			t.Errorf("%+v %s: %v", c.cal, c.kv, err)
		}
	}
}
