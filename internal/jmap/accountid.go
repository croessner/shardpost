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

// The account ids JMAP clients see. By default the id is the canonical
// account name. That is no valid Id where the name is a mail address:
// RFC 8620 1.2 allows A-Z a-z 0-9 - and _ only. With UniqueAccountID, the
// id is the value of the attribute that the authentication backend names
// as the unique user id (auth.Result.UniqueUserIDField), for the personal
// account from the login itself and for the owner of a shared account from
// an identity lookup. Inside the server an account is still its name: the
// store, the ACLs, the cursors and the logs know nothing of these ids.
//
// An id is never guessed. A client keys what it stores by it, so an
// account whose id cannot be read right now is unavailable (its own) or
// left out (a shared one) rather than served under another id.

const (
	// publicAccountID is the id of the public account where ids come
	// from an attribute; model.PublicNamespace is no valid Id. No user
	// may have it.
	publicAccountID = "_public"

	// goneAccountID begins the id of an account that has none, where
	// something still names it.
	goneAccountID = "_gone-"

	// accountIDTTL is how long a looked-up id is used without asking
	// again, accountIDRetry how long a lookup that gave none, or one that
	// failed for an account whose id is known, is not repeated, and
	// accountIDPause the same for a failure without a known id.
	accountIDTTL   = 15 * time.Minute
	accountIDRetry = 30 * time.Second
	accountIDPause = 5 * time.Second

	// accountIDUnread is how long the session state names an account
	// whose lookup failed. Then a client fetches the session again, and
	// the lookup is repeated even if nothing else asks for it.
	accountIDUnread = time.Minute

	// accountIDBudget bounds the time the lookups of one request take in
	// all, and with it a single one.
	accountIDBudget = 5 * time.Second
	maxAccountIDs   = 50000
)

var (
	// errNoAccountID is an account without a usable id.
	errNoAccountID = errors.New("no usable JMAP account id")
	// errIDUnread is an account whose id cannot be read right now.
	errIDUnread = errors.New("JMAP account id not readable now")
)

// accountIDs knows the ids of accounts. The nil value uses the names.
type accountIDs struct {
	auth auth.Authenticator
	log  *slog.Logger
	now  func() time.Time
	// shard tells the accounts served here from others.
	shard ShardGate

	mu     sync.Mutex
	byName map[string]accountIDEntry
	byID   map[string]string
}

// accountIDEntry is what is known of one account; err is why it has no
// id, far that it is served on another shard. The backend is asked again
// after until.
type accountIDEntry struct {
	id    string
	err   error
	far   bool
	until time.Time
}

// newAccountIDs takes the ids from the authentication backend; nil unless
// unique is set.
func newAccountIDs(unique bool, a auth.Authenticator, shard ShardGate, log *slog.Logger) *accountIDs {
	if !unique {
		return nil
	}

	return &accountIDs{auth: a, log: log, now: time.Now, shard: shard,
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
	// for again before this one is refused. A third may take the id
	// meanwhile; that does not go on for ever.
	here, _ := d.shard.serves(res)

	for range 3 {
		other := d.claim(res.Account, id, !here)
		if other == "" {
			return id, nil
		}

		if err := d.stillHolds(ctx, other, id); err != nil {
			return "", fmt.Errorf("account %q: %w", res.Account, err)
		}
	}

	return "", fmt.Errorf("%w: account %q shares its one with others", errNoAccountID, res.Account)
}

// read takes the id out of a result: exactly one valid value.
func (d *accountIDs) read(res *auth.Result) (string, error) {
	attribute := res.UniqueUserIDField
	if attribute == "" {
		return "", fmt.Errorf("%w: the authentication backend names no unique user id for account %q", errNoAccountID, res.Account)
	}

	values := attributeValues(res, attribute)

	if len(values) != 1 {
		return "", fmt.Errorf("%w: account %q has %d values of %s", errNoAccountID, res.Account, len(values), attribute)
	}

	if !validID(values[0]) || values[0] == publicAccountID || strings.HasPrefix(values[0], goneAccountID) {
		return "", fmt.Errorf("%w: %s of account %q is no JMAP Id", errNoAccountID, attribute, res.Account)
	}

	return values[0], nil
}

// stillHolds returns an error when an account that had an id still has
// it, or that cannot be told.
func (d *accountIDs) stillHolds(ctx context.Context, name, id string) error {
	res, err := d.lookup(ctx, name, accountIDBudget)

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
// account, or the account a push worker follows. A lookup may take
// budget; without any left, only what is known already counts. The error
// is errIDUnread when the account may have an id that cannot be read now.
func (d *accountIDs) of(ctx context.Context, name string, budget time.Duration) (string, error) {
	switch {
	case d == nil:
		return name, nil
	case name == model.PublicNamespace:
		return publicAccountID, nil
	}

	known, ok := d.known(name)
	if ok && d.now().Before(known.until) {
		return known.id, known.err
	}

	if budget <= 0 {
		return d.unanswered(name, fmt.Errorf("%w: account %q: no time left to ask", errIDUnread, name), false)
	}

	within, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	res, err := d.lookup(within, name, budget)
	if err == nil {
		var id string
		if id, err = d.fromResult(within, res); err == nil {
			return id, nil
		}
	}

	err = fmt.Errorf("account id of %q: %w", name, err)

	if noSuchID(err) {
		d.store(name, accountIDEntry{err: err, until: d.now().Add(accountIDRetry)})

		return "", err
	}

	// A caller that went away, or had hardly any time left, says nothing
	// about the backend: the next one asks at once.
	return d.unanswered(name, fmt.Errorf("%w: %w", errIDUnread, err), ctx.Err() == nil && budget >= accountIDBudget/5)
}

// known is what is remembered of an account.
func (d *accountIDs) known(name string) (accountIDEntry, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	e, ok := d.byName[name]

	return e, ok
}

// settled is what is remembered of an account that need not be asked for
// again to name it as a principal: that it has no id counts as long as an id.
func (d *accountIDs) settled(name string) (accountIDEntry, bool) {
	e, ok := d.known(name)
	if !ok || e.err != nil && !noSuchID(e.err) {
		return e, false
	}

	until := e.until
	if e.err != nil {
		until = until.Add(accountIDTTL - accountIDRetry)
	}

	return e, d.now().Before(until)
}

// isFar reports whether an account was last seen on another shard.
func (d *accountIDs) isFar(name string) bool {
	e, _ := d.known(name)

	return e.far
}

// unread reports whether the last lookup of an account failed a short
// while ago and its id is not known.
func (d *accountIDs) unread(name string) bool {
	if d == nil {
		return false
	}

	e, ok := d.known(name)

	return ok && errors.Is(e.err, errIDUnread) && d.now().Before(e.until.Add(accountIDUnread))
}

// unanswered is the id of an account the backend gave no answer for: the
// one last seen, since an id does not change, or err. With pause, the
// account is not asked for again for a moment. Another account is: the
// failure may be this one's alone.
func (d *accountIDs) unanswered(name string, err error, pause bool) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	e, ok := d.byName[name]
	if ok && e.err == nil {
		if pause {
			e.until = d.now().Add(accountIDRetry)
			d.byName[name] = e
		}

		return e.id, nil
	}

	until := d.now()
	if pause {
		until = until.Add(accountIDPause)
	}

	d.put(name, accountIDEntry{err: err, until: until})

	return "", err
}

// noSuchID tells an account without an id from one whose id could not be
// read.
func noSuchID(err error) bool {
	return errors.Is(err, auth.ErrInvalid) || errors.Is(err, errNoAccountID)
}

// lookup resolves an account name to that very account.
func (d *accountIDs) lookup(ctx context.Context, name string, timeout time.Duration) (*auth.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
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

// claim records the id of an account, unless another account has it: that
// one is returned. An id that is not the one seen before is logged: clients
// take the account for a new one.
func (d *accountIDs) claim(name, id string, far bool) (other string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if other, ok := d.byID[id]; ok && other != name {
		return other
	}

	if was, ok := d.byName[name]; ok && was.err == nil && was.id != id {
		d.log.Warn("jmap: the account id changed", "account", name)
	}

	d.put(name, accountIDEntry{id: id, far: far, until: d.now().Add(accountIDTTL)})

	return ""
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

	d.put(name, e)
}

// put is store for a caller that holds the lock. At the bound, a tenth of
// the entries makes room, whichever the map gives first: the others keep
// their ids for a backend that is away.
func (d *accountIDs) put(name string, e accountIDEntry) {
	d.drop(name)

	if len(d.byName) >= maxAccountIDs {
		n := maxAccountIDs / 10

		for other := range d.byName {
			if n--; n < 0 {
				break
			}

			d.drop(other)
		}
	}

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
// one has the id. It walks as many owners as the session resource looks
// at: that one lists MaxAccounts accounts and passes over owners it does
// not list.
func (s *Server) findOwner(sess *session, id string) (string, error) {
	var failed error

	for owner, n := "", s.sessionPointers(); n > 0; n-- {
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

		got, err := sess.idOf(owner)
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

// goneID is the id of an account that has none: one that names no account.
func goneID(name string) string {
	sum := sha256.Sum256([]byte(name))

	return goneAccountID + hex.EncodeToString(sum[:16])
}

// isGoneID reports whether an id is one of goneID.
func (s *Server) isGoneID(id string) bool {
	return s.ids != nil && strings.HasPrefix(id, goneAccountID)
}

// noticeAccountID is the account id a share notification names. The account may be gone since; the id is then one that names no account.
func (s *session) noticeAccountID(owner string) (string, error) {
	id, err := s.idOf(owner)
	if noSuchID(err) {
		return goneID(owner), nil
	}

	return id, err
}

// idOf is the account id of an owner. The lookups of one request share
// accountIDBudget, so a backend that hangs or is slow holds up a request
// with many shared accounts once, not once per account.
func (s *session) idOf(owner string) (string, error) {
	budget, start := accountIDBudget, time.Now()

	if s.views != nil {
		budget -= s.views.lookups

		defer func() { s.views.lookups += time.Since(start) }()
	}

	return s.srv.ids.of(s.context(), owner, budget)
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
