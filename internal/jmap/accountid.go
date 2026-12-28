package jmap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"shardpost/internal/auth"
	"shardpost/internal/model"
)

// The account ids JMAP clients see. Without jmap.account_id_attribute
// the id is the canonical account name. That is no valid Id where the
// name is a mail address: RFC 8620 1.2 allows A-Z a-z 0-9 - and _ only.
// With the attribute, the id is its value as the authentication backend
// returns it, for the personal account from the login itself and for the
// owner of a shared account from an identity lookup. Inside the server an
// account is still its name: the store, the ACLs, the cursors and the
// logs know nothing of these ids.
//
// An id is never guessed. A client keys what it stores by it, so an
// account whose id cannot be read right now is unavailable (its own) or
// left out (a shared one) rather than served under another id.

const (
	// publicAccountID is the id of the public account where ids come
	// from an attribute; model.PublicNamespace is no valid Id. No user
	// may have it.
	publicAccountID = "_public"

	// accountIDTTL is how long a looked-up id is used without asking
	// again, accountIDRetry how long a lookup that gave none is not
	// repeated.
	accountIDTTL   = 15 * time.Minute
	accountIDRetry = 30 * time.Second

	accountIDLookupTimeout = 5 * time.Second
	directoryPause         = 5 * time.Second
	maxAccountIDs          = 10000
)

var (
	// errNoAccountID is an account without a usable id.
	errNoAccountID = errors.New("no usable JMAP account id")
	// errDirectoryDown is a lookup not made because one just failed.
	errDirectoryDown = errors.New("the authentication backend did not answer a moment ago")
)

// accountIDs knows the ids of accounts. The nil value uses the names.
type accountIDs struct {
	attribute string
	auth      auth.Authenticator
	log       *slog.Logger
	now       func() time.Time

	mu sync.Mutex
	// downUntil is until when a backend that did not answer is not asked.
	downUntil time.Time
	byName    map[string]accountIDEntry
	byID      map[string]string
}

// accountIDEntry is what is known of one account; err is why it has no
// id.
type accountIDEntry struct {
	id  string
	err error
	at  time.Time
}

// newAccountIDs reads the ids from an attribute; nil without one.
func newAccountIDs(attribute string, a auth.Authenticator, log *slog.Logger) *accountIDs {
	if attribute == "" {
		return nil
	}

	return &accountIDs{attribute: attribute, auth: a, log: log, now: time.Now,
		byName: map[string]accountIDEntry{}, byID: map[string]string{}}
}

// fromResult is the id of the account an authentication or a lookup
// named, and remembers it.
func (d *accountIDs) fromResult(ctx context.Context, res *auth.Result) (string, error) {
	if d == nil {
		return res.Account, nil
	}

	id, err := d.read(res)
	if err != nil {
		return "", err
	}

	// Two accounts with one id would show one user the other's data in a
	// client. The other one may have been renamed since, so it is asked
	// for again before this one is refused.
	if other, ok := d.holder(id); ok && other != res.Account {
		if err := d.stillHolds(ctx, other, id); err != nil {
			return "", fmt.Errorf("account %q: %w", res.Account, err)
		}
	}

	d.remember(res.Account, id)

	return id, nil
}

// read takes the id out of a result: exactly one valid value.
func (d *accountIDs) read(res *auth.Result) (string, error) {
	values := attributeValues(res, d.attribute)

	if len(values) != 1 {
		return "", fmt.Errorf("%w: account %q has %d values of %s", errNoAccountID, res.Account, len(values), d.attribute)
	}

	if !validID(values[0]) || values[0] == publicAccountID {
		return "", fmt.Errorf("%w: %s of account %q is no JMAP Id", errNoAccountID, d.attribute, res.Account)
	}

	return values[0], nil
}

// stillHolds returns an error when an account that had an id still has
// it, or that cannot be told.
func (d *accountIDs) stillHolds(ctx context.Context, name, id string) error {
	res, err := d.lookup(ctx, name)

	switch {
	case errors.Is(err, auth.ErrInvalid):
		d.forget(name)

		return nil
	case err != nil:
		return err
	}

	if now, err := d.read(res); err == nil && now == id {
		return fmt.Errorf("%w: account %q has the same one", errNoAccountID, name)
	}

	d.forget(name)

	return nil
}

// of is the id of an account known by name only: the owner of a shared
// account, or the account a push worker follows.
func (d *accountIDs) of(ctx context.Context, name string) (string, error) {
	switch {
	case d == nil:
		return name, nil
	case name == model.PublicNamespace:
		return publicAccountID, nil
	}

	known, ok, down := d.known(name)
	if ok && (known.err != nil || d.now().Sub(known.at) < accountIDTTL) {
		return known.id, known.err
	}

	err := errDirectoryDown

	if !down {
		var id string
		if id, err = d.ask(ctx, name); err == nil {
			return id, nil
		}
	}

	if noSuchID(err) {
		d.store(name, accountIDEntry{err: err, at: d.now()})

		return "", err
	}

	// The backend does not answer. An id does not change, so the one
	// last seen is right.
	if ok {
		return known.id, nil
	}

	return "", err
}

// known is what is remembered of an account, without a refusal that is
// due to be asked again, and whether the backend is left alone now.
func (d *accountIDs) known(name string) (e accountIDEntry, ok, down bool) {
	now := d.now()

	d.mu.Lock()
	defer d.mu.Unlock()

	e, ok = d.byName[name]
	if ok && e.err != nil && now.Sub(e.at) >= accountIDRetry {
		e, ok = accountIDEntry{}, false
	}

	return e, ok, now.Before(d.downUntil)
}

// ask looks an id up. A backend that does not answer is left alone for a
// moment, so that a request with many shared accounts waits for it once.
func (d *accountIDs) ask(ctx context.Context, name string) (string, error) {
	res, err := d.lookup(ctx, name)
	if err == nil {
		var id string
		if id, err = d.fromResult(ctx, res); err == nil {
			return id, nil
		}
	}

	// A caller that went away says nothing about the backend.
	if !noSuchID(err) && ctx.Err() == nil {
		d.mu.Lock()
		d.downUntil = d.now().Add(directoryPause)
		d.mu.Unlock()
	}

	return "", fmt.Errorf("account id of %q: %w", name, err)
}

// noSuchID tells an account without an id from one whose id could not be
// read.
func noSuchID(err error) bool {
	return errors.Is(err, auth.ErrInvalid) || errors.Is(err, errNoAccountID)
}

// lookup resolves an account name to that very account.
func (d *accountIDs) lookup(ctx context.Context, name string) (*auth.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, accountIDLookupTimeout)
	defer cancel()

	res, err := d.auth.Lookup(ctx, name, "jmap", nil)
	if err != nil {
		return nil, err
	}

	if res.Account != name {
		return nil, auth.ErrInvalid
	}

	return res, nil
}

// holder is the account last seen with an id.
func (d *accountIDs) holder(id string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	name, ok := d.byID[id]

	return name, ok
}

// remember records the id of an account. An id that is not the one seen
// before is logged: clients take the account for a new one.
func (d *accountIDs) remember(name, id string) {
	d.mu.Lock()
	was, ok := d.byName[name]
	d.mu.Unlock()

	if ok && was.err == nil && was.id != id {
		d.log.Warn("jmap: the account id changed", "account", name, "attribute", d.attribute)
	}

	d.store(name, accountIDEntry{id: id, at: d.now()})
}

// forget drops what is known of an account.
func (d *accountIDs) forget(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.drop(name)
}

// drop is forget for a caller that holds the lock.
func (d *accountIDs) drop(name string) {
	if was, ok := d.byName[name]; ok && was.err == nil && d.byID[was.id] == name {
		delete(d.byID, was.id)
	}

	delete(d.byName, name)
}

// store replaces the entry of an account.
func (d *accountIDs) store(name string, e accountIDEntry) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if len(d.byName) >= maxAccountIDs {
		clear(d.byName)
		clear(d.byID)
	}

	d.drop(name)
	d.byName[name] = e

	if e.err == nil {
		d.byID[e.id] = name
	}
}

// ownerOf is the account an id names for a user: one that shares with
// it, or "" for none. An id not seen yet in this process is looked for
// among the owners the session resource would list.
func (s *Server) ownerOf(sess *session, id string) (string, error) {
	d := s.ids

	switch {
	case d == nil:
		return id, nil
	case id == publicAccountID:
		return model.PublicNamespace, nil
	case !validID(id):
		return "", nil
	}

	if name, ok := d.holder(id); ok {
		return name, nil
	}

	if s.o.Sharing.SharedPrefix == "" {
		return "", nil
	}

	return s.findOwner(sess, id)
}

// findOwner asks for the ids of the owners who share with a user until
// one has the id.
func (s *Server) findOwner(sess *session, id string) (string, error) {
	var failed error

	for owner, n := "", 0; n < s.o.Sharing.MaxAccounts; n++ {
		next, ok, err := model.NextSharedOwner(sess.own, owner)
		if err != nil {
			return "", err
		}

		if !ok || next == owner {
			break
		}

		owner = next

		if strings.HasPrefix(owner, "~") {
			continue
		}

		got, err := s.ids.of(sess.context(), owner)
		if err == nil && got == id {
			return owner, nil
		}

		if err != nil && !noSuchID(err) {
			failed = err
		}
	}

	// Not found, unless one of them could not be asked.
	return "", failed
}

// noticeAccountID is the account id a share notification names. The
// owner may be gone since; the id is then one that names no account.
func (s *session) noticeAccountID(owner string) (string, error) {
	id, err := s.srv.ids.of(s.context(), owner)
	if noSuchID(err) {
		sum := sha256.Sum256([]byte(owner))

		return "_gone-" + hex.EncodeToString(sum[:16]), nil
	}

	return id, err
}

// context is the context lookups of a session run under.
func (s *session) context() context.Context {
	if s.views != nil && s.views.ctx != nil {
		return s.views.ctx
	}

	return context.Background()
}

// personalID is the id of the user's own account.
func (s *session) personalID() string {
	if s.id == "" {
		return s.account
	}

	return s.id
}

// validID reports whether a string is an Id (RFC 8620 1.2).
func validID(id string) bool {
	if id == "" || len(id) > 255 {
		return false
	}

	for _, c := range []byte(id) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}

	return true
}

// attributeValues are the values of an attribute, whose name is matched
// without regard to case, as LDAP names are.
func attributeValues(res *auth.Result, name string) []string {
	var values []string

	for n, vals := range res.Attributes {
		if strings.EqualFold(n, name) {
			values = append(values, vals...)
		}
	}

	return values
}
