package config

import (
	"fmt"
	"net/netip"
	"net/url"
)

// kvIndexOff is the value of admin.kv_index without the hint index, and
// so without the queues in it.
const kvIndexOff = "off"

// Calendar configures a calendar server (SyncBinder) that is handed the
// messages about events: invitations, changes, cancellations and
// answers. Without a url nothing is handed over.
type Calendar struct {
	// URL is the address of the calendar server that takes messages:
	// https, or http to a loopback address.
	URL string `mapstructure:"url" env:"CALENDAR_URL"`
	// Token authorizes handing messages in, and should be good for
	// nothing else there.
	Token     string `mapstructure:"token" env:"CALENDAR_TOKEN" secret:"true"`
	TokenFile string `mapstructure:"token_file" env:"CALENDAR_TOKEN_FILE"`
	// CA is a file with the authorities of the server's certificate; ""
	// takes the system's.
	CA string `mapstructure:"ca" env:"CALENDAR_CA"`
	// AuthservID is the name of the mail server whose
	// Authentication-Results are believed (RFC 8601). It has to remove
	// such fields that arrive from outside. Empty: no message counts as
	// authenticated.
	AuthservID string `mapstructure:"authserv_id" env:"CALENDAR_AUTHSERV_ID"`
	// TimeoutSeconds bounds one attempt, RetrySeconds how long a message
	// is tried again, MaxBytes the calendar part of a message.
	TimeoutSeconds int64 `mapstructure:"timeout_seconds" env:"CALENDAR_TIMEOUT_SECONDS" validate:"gte=1,lte=120"`
	RetrySeconds   int64 `mapstructure:"retry_seconds" env:"CALENDAR_RETRY_SECONDS" validate:"gte=60,lte=1209600"`
	MaxBytes       int64 `mapstructure:"max_bytes" env:"CALENDAR_MAX_BYTES" validate:"gte=1024,lte=2097152"`
}

// Enabled reports whether messages are handed over.
func (c Calendar) Enabled() bool { return c.URL != "" }

// checkCalendar validates the calendar server and what it needs of the
// admin store.
func (c *Config) checkCalendar() error {
	if !c.Calendar.Enabled() {
		return nil
	}

	if err := checkServiceURL(c.Calendar.URL); err != nil {
		return fmt.Errorf("calendar.url: %w", err)
	}

	if c.Calendar.Token == "" {
		return fmt.Errorf("calendar.url needs calendar.token or calendar.token_file")
	}

	if c.Admin.KVIndex == kvIndexOff {
		return fmt.Errorf("calendar.url needs admin.kv_index write or read")
	}

	return nil
}

// checkServiceURL checks the address of another service that is sent
// credentials: https, or http that stays on this host.
func checkServiceURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("an absolute URL without user, query and fragment is needed")
	}

	if u.Scheme == SchemeHTTPS {
		return nil
	}

	if ip, err := netip.ParseAddr(u.Hostname()); u.Scheme == SchemeHTTP && err == nil && ip.IsLoopback() {
		return nil
	}

	return fmt.Errorf("https is needed (http only to a loopback address)")
}
