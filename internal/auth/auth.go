// Package auth defines the authentication contract of the front-ends. The
// front-ends never see how a credential is verified; they hand over what
// the client presented (password or bearer token) plus connection context
// and get back an account name to open the store with.
package auth

import (
	"context"
	"errors"
	"maps"
	"net"
	"slices"
	"strings"
	"time"
)

// Request is one authentication attempt.
type Request struct {
	Username  string
	Password  string // for PLAIN / LOGIN / USER+PASS
	Token     string // for XOAUTH2 / OAUTHBEARER
	Mechanism string // PLAIN, LOGIN, XOAUTH2, OAUTHBEARER
	Protocol  string // imap, pop3, lmtp, sieve, jmap
	Client    net.Addr
	Local     net.Addr
	TLS       bool
	// Attempt is the 1-based ordinal of this login attempt on its
	// connection (1 + the failed attempts before it), which Nauthilus
	// reads as auth_login_attempt; 0 means not set. IMAP, POP3 and
	// ManageSieve set it, JMAP and LMTP have no connection to count on.
	// It is not part of the auth cache key.
	Attempt uint
}

// Result is a successful authentication.
type Result struct {
	// Account is the canonical account name the store is opened with.
	// It may differ from the login name (aliases, case folding).
	Account string
	// Attributes are the backend's attributes (LDAP fields such as the
	// quota), when the backend returns any.
	Attributes map[string][]string
	// DisplayName is the account holder's name, when the backend names
	// the attribute that carries it (Nauthilus display_name_field).
	DisplayName string
	// UniqueUserIDField names the attribute that holds the account's
	// unique and lasting id, when the backend says which one it is
	// (Nauthilus unique_user_id_field).
	UniqueUserIDField string
	// Expiry is when the credential stops being valid, when the backend
	// knows it (the exp claim of an introspected bearer token); zero
	// means unknown. The auth cache keeps no entry beyond it.
	Expiry time.Time
}

// Clone returns a deep copy: the attribute map and its value slices
// are not shared with r.
func (r *Result) Clone() *Result {
	if r == nil {
		return nil
	}

	c := *r
	if r.Attributes != nil {
		c.Attributes = maps.Clone(r.Attributes)
		for k, v := range c.Attributes {
			c.Attributes[k] = slices.Clone(v)
		}
	}

	return &c
}

var (
	// ErrInvalid is a definitive "wrong credentials".
	ErrInvalid = errors.New("authentication failed")
	// ErrTemporary means the backend could not decide right now.
	ErrTemporary = errors.New("authentication temporarily unavailable")
)

// LoginAttempts counts the refused logins of one connection, for the
// attempt ordinal Nauthilus reads (1 + the refusals before it, as nginx
// and Dovecot send it). A temporary failure is no refusal. The zero
// value is ready; it is not safe for concurrent use, which a
// connection's command loop never needs.
type LoginAttempts struct{ refused uint }

// Authenticate stamps r with the ordinal of this attempt, asks a and
// counts a refusal.
func (l *LoginAttempts) Authenticate(ctx context.Context, a Authenticator, r Request) (*Result, error) {
	r.Attempt = l.refused + 1

	res, err := a.Authenticate(ctx, r)
	if err != nil && !errors.Is(err, ErrTemporary) {
		l.refused++
	}

	return res, err
}

// Authenticator verifies credentials and resolves recipients.
type Authenticator interface {
	Authenticate(ctx context.Context, r Request) (*Result, error)
	// Lookup resolves an envelope recipient (LMTP RCPT TO) to the account
	// that owns it, without credentials. ErrInvalid: no such recipient.
	Lookup(ctx context.Context, address, protocol string, client net.Addr) (*Result, error)
}

// Static is the test-profile user database ("USERS=test:test,load*:test"). A name
// ending in "*" matches every user with that prefix (load tests).
type Static map[string]string

func (s Static) password(user string) (string, bool) {
	if pw, ok := s[user]; ok {
		return pw, true
	}

	for pattern, pw := range s {
		if strings.HasSuffix(pattern, "*") && strings.HasPrefix(user, strings.TrimSuffix(pattern, "*")) {
			return pw, true
		}
	}

	return "", false
}

// Authenticate implements Authenticator (passwords only; tokens are
// accepted when they equal the password, which is enough for tests).
func (s Static) Authenticate(_ context.Context, r Request) (*Result, error) {
	pw, ok := s.password(r.Username)
	if !ok {
		return nil, ErrInvalid
	}

	secret := r.Password
	if r.Token != "" {
		secret = r.Token
	}

	if secret != pw {
		return nil, ErrInvalid
	}

	return &Result{Account: r.Username}, nil
}

// Lookup implements Authenticator: the local part of the address is the
// account.
func (s Static) Lookup(_ context.Context, address, _ string, _ net.Addr) (*Result, error) {
	user := strings.ToLower(strings.TrimSpace(strings.Trim(address, "<>")))
	if i := strings.LastIndex(user, "@"); i >= 0 {
		user = user[:i]
	}

	if _, ok := s.password(user); !ok {
		return nil, ErrInvalid
	}

	return &Result{Account: user}, nil
}
