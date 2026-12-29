package jmap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"shardpost/internal/auth"
	"shardpost/internal/model"
	"shardpost/internal/sharenotice"
)

// Principals (RFC 9670 2). A principal is an account of this server, an
// individual; its id is the id of that account (see accountIDs): the
// canonical account name, or the unique user id with UniqueAccountID. Its
// name is the account name, which is the ACL identifier of RFC 4314 and,
// where it is an address, its email. ACLs are kept by name, so the ids are
// translated here; an ACL identifier that belongs to no account (any more)
// has an id that names none, so that a client can still take it out.
//
// There is no directory listing behind this, deliberately. The
// authentication backend resolves one address at a time (Lookup), and
// the principals a user can see are:
//
//   - the user itself;
//   - the owners who share mailboxes with it (its pointers, as far as the
//     session lists shared accounts);
//   - the identifiers in the ACLs of its own mailboxes;
//   - an account named exactly, by an email condition of Principal/query
//     or an id of Principal/get or shareWith, that the backend resolves
//     to the very account with that address or id on this shard. An alias, an unknown address
//     and an account of another shard are all no result, after the same
//     lookup. Such lookups are bounded per request.
//
// Nothing searches the directory by a part of a name. The Principal and
// ShareNotification objects are kept in the personal account, which is
// the account of the principals capability.

// The capabilities of RFC 9670 and of JMAP Mail Sharing
// (draft-ietf-jmap-mail-sharing): principals is offered in the session;
// principals:owner only ever names the owner of an account; mail:share
// says that Mailbox has shareWith and myRights has mayShare.
const (
	CapPrincipals      = "urn:ietf:params:jmap:principals"
	CapPrincipalsOwner = "urn:ietf:params:jmap:principals:owner"
	CapMailShare       = "urn:ietf:params:jmap:mail:share"
)

// PrincipalOptions configure principals and share notifications.
type PrincipalOptions struct {
	// MaxLookups bounds the accounts one API request may look up in the
	// authentication backend by an exact address.
	MaxLookups int
	// MaxVisible bounds the principals a user sees without a lookup.
	MaxVisible int
	// MissPerMinute is how many lookups of addresses that are no
	// principal here one account may make per minute, across requests.
	MissPerMinute int
	// Notices writes the share notifications of the grantees whose
	// rights a shareWith changes, and bounds what an account keeps.
	Notices *sharenotice.Recorder
}

// The bounds a configuration that says nothing gets.
const (
	defaultMaxPrincipalLookups = 5
	defaultMaxPrincipals       = 1000
	// principalLookupTimeout bounds one lookup of the backend.
	principalLookupTimeout = 5 * time.Second
	// maxPrincipalID is the longest id RFC 8620 1.2 allows.
	maxPrincipalID = 255
)

// principalDefaults fills in the bounds left at zero; the notices are
// written into the grantees' namespaces through the front-end's store.
func principalDefaults(o PrincipalOptions, store Store) PrincipalOptions {
	if o.MaxLookups <= 0 {
		o.MaxLookups = defaultMaxPrincipalLookups
	}

	if o.MaxVisible <= 0 {
		o.MaxVisible = defaultMaxPrincipals
	}

	if o.Notices == nil && store != nil {
		o.Notices = &sharenotice.Recorder{Store: store}
	}

	return o
}

// The Principal properties.
const (
	propPrincipalType = "type"
	propTimeZone      = "timeZone"
	propCapabilities  = "capabilities"
	propAccounts      = "accounts"
	// principalIndividual is the one type of principal here: an account.
	principalIndividual = "individual"
)

// principalProperties are the properties of a Principal.
var principalProperties = map[string]bool{
	propID: true, propPrincipalType: true, propName: true, propDescription: true, propEmail: true,
	propTimeZone: true, propCapabilities: true, propAccounts: true,
}

// isPrincipalName reports whether an ACL identifier can be a principal:
// that of an account — not "anyone", not a negative or reserved one —
// within the length of a JMAP id and without spaces or control characters.
func isPrincipalName(id string) bool {
	return id != "" && len(id) <= maxPrincipalID && sharenotice.Notifies(id) &&
		strings.IndexFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

// emailOf is the email of a principal: its account name where that is an
// address, null otherwise.
func emailOf(name string) any {
	if strings.Contains(name, "@") {
		return name
	}

	return nil
}

// principal is a principal by its id and its account name, the ACL
// identifier.
type principal struct{ id, name string }

// principalCache is what one API request learned about principals: the
// lookups it made, the principals the user sees, and the shared accounts
// opened for Principal.accounts.
type principalCache struct {
	lookups int
	// found are the answers to lookups by what was asked for, an address
	// or an id; nil is none.
	found map[string]*principal
	base  *visibleSet
	// ids are the principal ids of names, opened the shared accounts by
	// the name of the owner.
	// unsure are the names taken for no account without asking now.
	ids    map[string]string
	unsure map[string]bool
	opened map[string]*account
}

// pcache is the request's principal cache.
func (s *session) pcache() *principalCache {
	if s.principals == nil {
		s.principals = &principalCache{}
	}

	if s.principals.found == nil {
		s.principals.found = map[string]*principal{}
		s.principals.ids = map[string]string{}
		s.principals.unsure = map[string]bool{}
		s.principals.opened = map[string]*account{}
	}

	return s.principals
}

// ownView is the store view of the user's own namespace.
func (s *session) ownView() model.User {
	if s.own != nil {
		return s.own
	}

	return s.user
}

// principalID is the principal id of an account name. An identifier that is
// no account here (any more), or one without a usable id, has an id of its
// own that names no account.
//
// Anything can be written into an ACL, so its identifiers are the same
// oracle as an exact lookup (missBudget): one that turns out to be no
// account here costs a miss, of a bucket of its own, and is not asked for
// again as long as an id would not be. Without a miss left, an identifier
// is what it was last known to be, or no account. That is never an error:
// others can fill an ACL the user has to read.
func (s *session) principalID(name string) (string, error) {
	d := s.srv.ids

	switch {
	case d == nil:
		return name, nil
	case name == s.account:
		return s.personalID(), nil
	}

	c := s.pcache()
	if id, ok := c.ids[name]; ok {
		return id, nil
	}

	e, fresh := d.settled(name)

	switch {
	case fresh:
	case s.srv.aclMisses.allow(s.account):
		var err error
		if e, err = s.askPrincipal(name); err != nil {
			return "", err
		}
	case e.id == "":
		c.unsure[name] = true
	}

	id, err := s.shownID(name, e)
	if err == nil {
		c.ids[name] = id
	}

	return id, err
}

// shownID is the principal id of an account name of which e is known.
func (s *session) shownID(name string, e accountIDEntry) (string, error) {
	switch {
	case e.err != nil || e.id == "":
		return goneID(name), nil
	case !e.far:
		return e.id, nil
	}

	// An account of another shard is none here, unless it still shares with
	// the user from this one.
	refs, _, err := model.ListSharedN(s.ownView(), name, 1)
	if err != nil {
		return "", err
	}

	if len(refs) == 0 {
		return goneID(name), nil
	}

	return e.id, nil
}

// askPrincipal asks the backend for the id of an ACL identifier. The entry
// says why there is none; the error is that of a backend that cannot tell.
func (s *session) askPrincipal(name string) (accountIDEntry, error) {
	id, err := s.idOf(name)
	if err != nil && !noSuchID(err) {
		return accountIDEntry{}, err
	}

	e := accountIDEntry{id: id, err: err, far: s.srv.ids.isFar(name)}
	result := lookupFound

	switch {
	case err != nil:
		result = lookupUnknown
	case e.far:
		result = lookupForeign
	}

	if result != lookupFound {
		s.srv.aclMisses.miss(s.account)
	}

	s.srv.logLookup(s, name, result)

	return e, nil
}

// visibleSet is the principals a user sees without a lookup, in the order
// of their names with the user first.
type visibleSet struct {
	all    []principal
	byID   map[string]*principal
	byName map[string]*principal
	more   bool
}

// visiblePrincipals reads the principals the user sees without a lookup,
// once per request.
func (s *Server) visiblePrincipals(sess *session) (*visibleSet, error) {
	c := sess.pcache()
	if c.base != nil {
		return c.base, nil
	}

	cand := map[string]bool{}
	own := sess.ownView()

	if s.o.Sharing.SharedPrefix != "" {
		if err := s.sharingOwners(own, sess.account, cand); err != nil {
			return nil, err
		}
	}

	boxes, err := own.ListMailboxes()
	if err != nil {
		return nil, err
	}

	for i := range boxes {
		for id := range boxes[i].ACL {
			if id != sess.account && isPrincipalName(id) {
				cand[id] = true
			}
		}
	}

	others := make([]string, 0, len(cand))
	for id := range cand {
		others = append(others, id)
	}

	sort.Strings(others)

	vs := &visibleSet{}

	if limit := s.o.Principals.MaxVisible - 1; len(others) > limit {
		s.logOnce("principals:"+sess.account, "jmap: principals cut at jmap.max_principals",
			"limit", s.o.Principals.MaxVisible)

		others, vs.more = others[:max(limit, 0)], true
	}

	if err := vs.fill(sess, append([]string{sess.account}, others...)); err != nil {
		return nil, err
	}

	c.base = vs

	return vs, nil
}

// fill adds the principals with these names. Without the id of one of them
// the set would be another one, so that is an error.
func (vs *visibleSet) fill(sess *session, names []string) error {
	vs.all = make([]principal, len(names))
	vs.byID, vs.byName = map[string]*principal{}, map[string]*principal{}

	for i, name := range names {
		id, err := sess.principalID(name)
		if err != nil {
			return err
		}

		p := &vs.all[i]
		*p = principal{id: id, name: name}
		vs.byID[id], vs.byName[name] = p, p
	}

	return nil
}

// sharingOwners adds the owners who share mailboxes with the user — the
// ones its pointers name that still have a pointer — as far as the
// session resource looks for shared accounts.
func (s *Server) sharingOwners(own model.User, login string, into map[string]bool) error {
	for owner, steps := "", 0; steps < s.o.Sharing.MaxAccounts; steps++ {
		next, ok, err := model.NextSharedOwner(own, owner)
		if err != nil {
			return err
		}

		if !ok || next == owner {
			return nil
		}

		owner = next

		if owner == login || !isPrincipalName(owner) {
			continue
		}

		refs, _, err := model.ListSharedN(own, owner, 1)
		if err != nil {
			return err
		}

		if len(refs) > 0 {
			into[owner] = true
		}
	}

	return nil
}

// withFound is the visible set and the principals this request found by
// a lookup, in the order of their names with the user first.
func (c *principalCache) withFound(vs *visibleSet) []principal {
	extra := map[string]*principal{}

	for _, p := range c.found {
		if p != nil && vs.byName[p.name] == nil {
			extra[p.name] = p
		}
	}

	out := slices.Clone(vs.all)

	for _, name := range slices.Sorted(maps.Keys(extra)) {
		out = append(out, *extra[name])
	}

	return out
}

// principalState is the state of the principals: a hash of the visible
// set and of what the shared accounts are made of (the accounts property
// follows them). It changes whenever the set can; a /changes between two
// states is not computed.
func (s *Server) principalState(sess *session, vs *visibleSet) string {
	h := sha256.New()

	for i := range vs.all {
		p := &vs.all[i]
		_, _ = h.Write([]byte(p.name + "\n"))

		if p.id != p.name {
			_, _ = h.Write([]byte(p.id + "\n"))
		}
	}

	_, _ = h.Write([]byte(strconv.FormatBool(vs.more) + "\n" + s.sharingFingerprint(sess)))

	return "p" + hex.EncodeToString(h.Sum(nil)[:8])
}

// descDirectoryDown is the answer when the backend cannot be asked.
const descDirectoryDown = "the directory cannot be asked right now"

// errLookupBudget is a lookup beyond jmap.max_principal_lookups.
var errLookupBudget = errors.New("the request made more principal lookups than jmap.max_principal_lookups")

// errMissBudget is a lookup refused because the account missed too often
// lately (see missBudget).
var errMissBudget = errors.New("too many lookups of addresses that are no principal here; try again later")

// lookupPrincipal resolves an address, or with byID an id, that the user
// does not see in the authentication backend: it is a principal when the
// backend knows the account with that very address or id and the account
// lives on this shard. An alias, an unknown address and an account of
// another shard all make the same lookup and are no result (nil). The
// answer is kept for the request.
//
// Where ids are not the names, an id is known only to a user who found the
// account by its address before (foundPrincipals): anybody else would
// learn the address from it.
//
// A lookup is bounded per request (jmap.max_principal_lookups) and its
// misses per account across requests (missBudget); it goes to the
// backend with the client's address, so that Nauthilus can account for
// it, and it is logged.
func (s *Server) lookupPrincipal(ctx context.Context, sess *session, key string, byID bool) (*principal, error) {
	c := sess.pcache()
	byID = byID && s.ids != nil

	asked := key
	if byID {
		asked = "id " + key // no address has a space
	}

	if p, ok := c.found[asked]; ok {
		return p, nil
	}

	ask, ok := s.askFor(sess, key, byID)
	if !ok {
		return nil, nil
	}

	if err := s.takeLookup(sess, key); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, principalLookupTimeout)
	defer cancel()

	res, err := s.o.Auth.Lookup(ctx, ask, "jmap", sess.clientAddr())

	p, result, err := s.lookupResult(ctx, ask, res, err)
	if p != nil && byID && p.id != key {
		p, result = nil, lookupUnknown
	}

	s.logLookup(sess, key, result)

	if result == lookupFailed {
		return nil, err
	}

	c.found[asked] = p

	switch {
	case p == nil:
		s.misses.miss(sess.account)
	case s.ids != nil:
		s.found.add(sess.account, p)
		c.found[p.name], c.found["id "+p.id] = p, p
	}

	return p, nil
}

// takeLookup counts a lookup, or says why it may not be made.
func (s *Server) takeLookup(sess *session, key string) error {
	c := sess.pcache()
	if c.lookups >= s.o.Principals.MaxLookups {
		return errLookupBudget
	}

	if !s.misses.allow(sess.account) {
		s.logLookup(sess, key, "refused: miss budget")

		return errMissBudget
	}

	c.lookups++

	return nil
}

// askFor is the address the backend is asked for to find an address or an
// id; not ok is what names no principal for this user.
func (s *Server) askFor(sess *session, key string, byID bool) (string, bool) {
	if byID {
		return s.found.name(sess.account, key)
	}

	return key, isPrincipalName(key) && key == strings.ToLower(key) && strings.Contains(key, "@")
}

// The results of a principal lookup, as they are logged.
const (
	lookupFound   = "found"
	lookupUnknown = "unknown"
	lookupAlias   = "alias"
	lookupForeign = "other shard"
	lookupNoID    = "no usable id"
	lookupFailed  = "failed"
)

// lookupResult classifies the backend's answer to a lookup of an address.
// The error is that of a failed one.
func (s *Server) lookupResult(ctx context.Context, ask string, res *auth.Result, err error) (*principal, string, error) {
	switch {
	case errors.Is(err, auth.ErrInvalid):
		return nil, lookupUnknown, nil
	case err != nil:
		return nil, lookupFailed, err
	}

	p := &principal{name: strings.ToLower(strings.TrimSpace(res.Account))}

	if p.name != ask || !isPrincipalName(p.name) {
		return nil, lookupAlias, nil
	}

	if here, _ := s.o.Shard.serves(res); !here {
		return nil, lookupForeign, nil
	}

	if s.ids == nil {
		p.id = p.name

		return p, lookupFound, nil
	}

	p.id, err = s.ids.fromResult(ctx, res)

	switch {
	case noSuchID(err):
		return nil, lookupNoID, nil
	case err != nil:
		return nil, lookupFailed, err
	}

	return p, lookupFound, nil
}

// logLookup logs one principal lookup: at Info with a hash of the
// address — addresses are personal data; the hash lets an operator tell
// repeated lookups of one address apart from many, and compare with an
// address it suspects — and at Debug with the address itself.
func (s *Server) logLookup(sess *session, address, result string) {
	sum := sha256.Sum256([]byte(address))
	hash := hex.EncodeToString(sum[:8])

	sess.log.Info("jmap: principal lookup", "address_sha256", hash, "result", result)
	sess.log.Debug("jmap: principal lookup address", "address_sha256", hash, "address", address)
}

// principalByID is the principal with an id if the user may see it, looking
// it up when it is not in the visible set; nil is none.
func (s *Server) principalByID(ctx context.Context, sess *session, id string) (*principal, error) {
	vs, err := s.visiblePrincipals(sess)
	if err != nil {
		return nil, err
	}

	if p := vs.byID[id]; p != nil {
		return p, nil
	}

	// One that an address of the same request found.
	for _, p := range sess.pcache().found {
		if p != nil && p.id == id {
			return p, nil
		}
	}

	return s.lookupPrincipal(ctx, sess, id, true)
}

// lookupError is the method error of a failed lookup.
func lookupError(sess *session, err error) *methodError {
	switch {
	case errors.Is(err, errLookupBudget):
		return &methodError{Type: errRequestTooLarge, Description: err.Error()}
	case errors.Is(err, errMissBudget):
		// RFC 8620 has no method-level rateLimit; serverUnavailable is
		// the error a client retries later.
		return &methodError{Type: errServerUnavailable, Description: err.Error()}
	}

	sess.log.Warn("jmap: principal lookup failed", "err", err)

	return &methodError{Type: errServerUnavailable, Description: descDirectoryDown}
}

// principalsError is the method error when the principals a user sees
// cannot be told: an id that is not readable now can be later.
func principalsError(sess *session, err error) *methodError {
	if errors.Is(err, errIDUnread) {
		return lookupError(sess, err)
	}

	return &methodError{Type: errServerFail, Description: err.Error()}
}

// principalAccounts is Principal.accounts: the accounts of the principal
// with a name that the user can reach — its own personal account, or the
// shared account of an owner who shares with it — or nil.
func (s *Server) principalAccounts(sess *session, name string) (map[string]Account, error) {
	if name == sess.account {
		return map[string]Account{sess.personalID(): s.account(sess)}, nil
	}

	if s.o.Sharing.SharedPrefix == "" {
		return nil, nil
	}

	c := sess.pcache()

	a, seen := c.opened[name]
	if !seen {
		var err error
		if a, err = s.openShared(sess, name); err != nil {
			return nil, err
		}

		c.opened[name] = a
	}

	if a == nil {
		return nil, nil
	}

	return map[string]Account{a.id: s.sharedAccountObject(a)}, nil
}

// principalObject renders a principal with the properties asked for. Its
// name is its account name: display names are the directory's, and a
// principal looks the same whoever asks and however it was found.
func (s *Server) principalObject(sess *session, p *principal, props *[]string) (map[string]any, error) {
	out := map[string]any{propID: p.id}

	put := func(key string, value any) {
		if selected(props, key) {
			out[key] = value
		}
	}

	put(propPrincipalType, principalIndividual)
	put(propName, p.name)
	put(propDescription, nil)
	put(propEmail, emailOf(p.name))
	put(propTimeZone, nil)
	put(propCapabilities, map[string]any{})

	if selected(props, propAccounts) {
		accounts, err := s.principalAccounts(sess, p.name)
		if err != nil {
			return nil, err
		}

		if accounts == nil {
			out[propAccounts] = nil
		} else {
			out[propAccounts] = accounts
		}
	}

	return out, nil
}

// principalGet implements Principal/get (RFC 9670 2.1). Without ids it
// returns the principals the user sees; an id it does not see is looked
// up, as an exact email condition of Principal/query is.
func principalGet(ctx context.Context, sess *session, args json.RawMessage) (any, *methodError) {
	var req getRequest
	if merr := forAccount(sess, args, &req); merr != nil {
		return nil, merr
	}

	if merr := checkRequested(req.Properties, principalProperties); merr != nil {
		return nil, merr
	}

	s := sess.srv

	vs, err := s.visiblePrincipals(sess)
	if err != nil {
		return nil, principalsError(sess, err)
	}

	want := make([]string, len(vs.all))
	for i := range vs.all {
		want[i] = vs.all[i].id
	}

	if req.IDs != nil {
		want = *req.IDs
	}

	if len(want) > sess.limits.MaxObjectsInGet {
		return nil, &methodError{Type: errRequestTooLarge, Description: descTooManyIDs}
	}

	out := &getResponse{AccountID: sess.accountID(), State: s.principalState(sess, vs),
		List: []map[string]any{}, NotFound: []string{}}
	done := map[string]bool{}

	for _, id := range want {
		if done[id] {
			continue
		}

		done[id] = true

		p, err := s.principalByID(ctx, sess, id)
		if err != nil {
			return nil, lookupError(sess, err)
		}

		if p == nil {
			out.NotFound = append(out.NotFound, id)
			continue
		}

		obj, err := s.principalObject(sess, p, req.Properties)
		if err != nil {
			return nil, &methodError{Type: errServerFail, Description: err.Error()}
		}

		out.List = append(out.List, obj)
	}

	return out, nil
}

// principalChanges implements Principal/changes (RFC 9670 2.2). The set
// a user sees is computed, not logged, so there is no delta to give: the
// current state has none, any other is cannotCalculateChanges, which the
// RFC foresees for a server backed by a directory.
func principalChanges(_ context.Context, sess *session, args json.RawMessage) (any, *methodError) {
	var req changesRequest
	if merr := forAccount(sess, args, &req); merr != nil {
		return nil, merr
	}

	if _, merr := changeLimit(req.MaxChanges); merr != nil {
		return nil, merr
	}

	s := sess.srv

	vs, err := s.visiblePrincipals(sess)
	if err != nil {
		return nil, principalsError(sess, err)
	}

	state := s.principalState(sess, vs)
	if req.SinceState != state {
		return nil, &methodError{Type: errCannotCalculateChanges,
			Description: "principals are not logged; fetch them again"}
	}

	return &changesResponse{AccountID: sess.accountID(), OldState: state, NewState: state,
		Created: []string{}, Updated: []string{}, Destroyed: []string{}}, nil
}

// principalSet implements Principal/set (RFC 9670 2.3): principals
// are the directory's, and every change is forbidden.
func principalSet(_ context.Context, sess *session, args json.RawMessage) (any, *methodError) {
	var req setRequest
	if merr := forAccount(sess, args, &req); merr != nil {
		return nil, merr
	}

	s := sess.srv

	vs, err := s.visiblePrincipals(sess)
	if err != nil {
		return nil, principalsError(sess, err)
	}

	state := s.principalState(sess, vs)
	if req.IfInState != nil && *req.IfInState != state {
		return nil, &methodError{Type: errStateMismatch}
	}

	out := newSetResponse(sess.accountID(), state)
	refuse := &setError{Type: setForbidden, Description: "principals are managed in the directory"}

	for cid := range req.Create {
		out.NotCreated[cid] = refuse
	}

	for id := range req.Update {
		out.NotUpdated[id] = refuse
	}

	for _, id := range req.Destroy {
		out.NotDestroyed[id] = refuse
	}

	return out, nil
}

// principalFilter is the filter of a Principal/query (RFC 9670 2.4.1).
type principalFilter struct {
	AccountIDs *[]string         `json:"accountIds"`
	Email      *string           `json:"email"`
	Name       *string           `json:"name"`
	Text       *string           `json:"text"`
	Type       *string           `json:"type"`
	TimeZone   *string           `json:"timeZone"`
	Operator   string            `json:"operator"`
	Conditions []principalFilter `json:"conditions"`
}

// principalFilterKeys are the properties a principal filter may have.
var principalFilterKeys = map[string]bool{
	"accountIds": true, propEmail: true, propName: true, "text": true, propPrincipalType: true,
	propTimeZone: true, filterOperator: true, filterConditions: true,
}

// principalSortKeys are the properties a Principal/query sorts by. RFC
// 9670 names none; these are the ones a principal here has.
var principalSortKeys = map[string]bool{propName: true, propEmail: true}

// operator implements opFilter.
func (f *principalFilter) operator() string { return f.Operator }

// conditionCount implements opFilter.
func (f *principalFilter) conditionCount() int { return len(f.Conditions) }

// principalChild is the i-th filter below an operator.
func principalChild(f *principalFilter, i int) *principalFilter { return &f.Conditions[i] }

// emails collects the email conditions of a filter, the addresses a
// query looks up.
func (f *principalFilter) emails(into map[string]bool) {
	if f.Email != nil {
		into[strings.ToLower(strings.TrimSpace(*f.Email))] = true
	}

	for i := range f.Conditions {
		f.Conditions[i].emails(into)
	}
}

// usesAccounts reports whether a filter has an accountIds condition,
// which needs Principal.accounts.
func (f *principalFilter) usesAccounts() bool {
	if f.AccountIDs != nil {
		return true
	}

	for i := range f.Conditions {
		if f.Conditions[i].usesAccounts() {
			return true
		}
	}

	return false
}

// principalView is what a filter condition reads of a principal.
type principalView struct {
	name     string
	accounts map[string]Account
}

// containsFold is a substring match without regard to ASCII case.
func containsFold(s, sub string) bool {
	return strings.Contains(collate(collationCasemap, s), collate(collationCasemap, sub))
}

// condition evaluates a filter condition: every property given has to
// hold. email, name and text are substring matches over what the user
// sees (RFC 9670 2.4.1); description and timeZone are null here.
func (f *principalFilter) condition(p *principalView) bool {
	email, _ := emailOf(p.name).(string)

	switch {
	case f.Email != nil && (email == "" || !containsFold(email, *f.Email)):
		return false
	case f.Name != nil && !containsFold(p.name, *f.Name):
		return false
	case f.Text != nil && !containsFold(p.name, *f.Text):
		return false
	case f.Type != nil && *f.Type != principalIndividual:
		return false
	case f.TimeZone != nil:
		return false
	}

	return f.AccountIDs == nil || p.hasAccount(*f.AccountIDs)
}

// hasAccount reports whether any of the ids is one of the principal's
// accounts.
func (p *principalView) hasAccount(ids []string) bool {
	for _, id := range ids {
		if _, ok := p.accounts[id]; ok {
			return true
		}
	}

	return false
}

// readPrincipalFilter decodes and checks a Principal/query filter; null
// is none.
func readPrincipalFilter(raw json.RawMessage) (*principalFilter, *methodError) {
	if len(raw) == 0 || string(raw) == jsonNull {
		return nil, nil
	}

	var f principalFilter
	if merr := decodeOpFilter(raw, &f, principalFilterKeys, "a principal", principalChild); merr != nil {
		return nil, merr
	}

	return &f, nil
}

// principalQuery implements Principal/query (RFC 9670 2.4) over the
// principals the user sees and the ones its email conditions name: each
// such address that the user does not see already is looked up, exactly
// and nothing else.
func principalQuery(ctx context.Context, sess *session, args json.RawMessage) (any, *methodError) {
	var req queryRequest
	if merr := forAccount(sess, args, &req); merr != nil {
		return nil, merr
	}

	filter, merr := readPrincipalFilter(req.Filter)
	if merr != nil {
		return nil, merr
	}

	if merr := checkSort(req.Sort, principalSortKeys); merr != nil {
		return nil, merr
	}

	s := sess.srv

	vs, err := s.visiblePrincipals(sess)
	if err != nil {
		return nil, principalsError(sess, err)
	}

	if filter != nil {
		addrs := map[string]bool{}
		filter.emails(addrs)

		for _, a := range sortedKeys(addrs) {
			if vs.byName[a] != nil {
				continue
			}

			if _, err := s.lookupPrincipal(ctx, sess, a, false); err != nil {
				return nil, lookupError(sess, err)
			}
		}
	}

	matched, merr := s.matchPrincipals(sess, sess.pcache().withFound(vs), filter)
	if merr != nil {
		return nil, merr
	}

	sortPrincipals(matched, req.Sort)

	ids := make([]string, len(matched))
	for i := range matched {
		ids[i] = matched[i].id
	}

	return page(sess.accountID(), s.principalState(sess, vs), ids, &req.paging)
}

// matchPrincipals evaluates a filter over the candidates.
func (s *Server) matchPrincipals(sess *session, cand []principal, filter *principalFilter) ([]principal, *methodError) {
	if filter == nil {
		return cand, nil
	}

	accounts := filter.usesAccounts()
	out := []principal{}

	for _, one := range cand {
		p := &principalView{name: one.name}

		if accounts {
			a, err := s.principalAccounts(sess, one.name)
			if err != nil {
				return nil, &methodError{Type: errServerFail, Description: err.Error()}
			}

			p.accounts = a
		}

		if matchOpFilter(filter, func(c *principalFilter) bool { return c.condition(p) }, principalChild) {
			out = append(out, one)
		}
	}

	return out, nil
}

// sortPrincipals applies the comparators, last key first, over the
// principals in their order. Name and email are both the account name; a principal
// without an address sorts first by email.
func sortPrincipals(all []principal, by []comparator) {
	for i := len(by) - 1; i >= 0; i-- {
		c := by[i]

		key := func(p principal) string {
			if c.Property == propEmail {
				e, _ := emailOf(p.name).(string)

				return collate(c.Collation, e)
			}

			return collate(c.Collation, p.name)
		}

		sort.SliceStable(all, func(a, b int) bool {
			if !c.ascending() {
				return key(all[b]) < key(all[a])
			}

			return key(all[a]) < key(all[b])
		})
	}
}

// principalQueryChanges implements Principal/queryChanges (RFC 9670 2.5):
// as for Principal/changes, there is no delta to compute, which the query
// announced with canCalculateChanges false.
func principalQueryChanges(_ context.Context, sess *session, args json.RawMessage) (any, *methodError) {
	var req queryRequest
	if merr := forAccount(sess, args, &req); merr != nil {
		return nil, merr
	}

	return nil, &methodError{Type: errCannotCalculateChanges,
		Description: "principal queries are not logged; run the query again"}
}
