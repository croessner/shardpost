package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"shardpost/internal/auth"
	"shardpost/internal/memstore"
	"shardpost/internal/model"
	"shardpost/internal/sharenotice"
)

// The ids of the fixture's accounts, as a directory's uid holds them.
const (
	uidTest  = "0F9A7C1E-3B52-4D0B-9C55-2A1F0E6D7B11"
	uidAlice = "alice-2"
)

// uidDirectory is an authentication backend that returns a uid attribute.
type uidDirectory struct {
	mu sync.Mutex
	// uids are the values per account; down makes every lookup fail
	// temporarily, broken those of one account.
	uids    map[string][]string
	names   string // the unique user id field it names
	down    bool
	broken  string
	lookups int
}

func (d *uidDirectory) result(name string) *auth.Result {
	d.mu.Lock()
	defer d.mu.Unlock()

	return &auth.Result{Account: name, Attributes: map[string][]string{"UID": d.uids[name]}, UniqueUserIDField: d.names}
}

func (d *uidDirectory) Authenticate(_ context.Context, r auth.Request) (*auth.Result, error) {
	if r.Password != "secret" {
		return nil, auth.ErrInvalid
	}

	return d.result(r.Username), nil
}

func (d *uidDirectory) Lookup(_ context.Context, name, _ string, _ net.Addr) (*auth.Result, error) {
	d.mu.Lock()
	d.lookups++
	down, uids := d.down || d.broken == name, d.uids[name]
	d.mu.Unlock()

	switch {
	case down:
		return nil, fmt.Errorf("%w: down", auth.ErrTemporary)
	case uids == nil:
		return nil, auth.ErrInvalid
	}

	return d.result(name), nil
}

func (d *uidDirectory) set(name string, uids ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.uids[name] = uids
}

func (d *uidDirectory) setDown(down bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.down = down
}

func newUIDDirectory() *uidDirectory {
	return &uidDirectory{uids: map[string][]string{"test": {uidTest}, "alice": {uidAlice}, "bob": {"bob-3"}, "carol": {"carol-4"}}}
}

func withIDs(d *uidDirectory) func(*Options) {
	return func(o *Options) { o.Auth, o.AccountID = d, AccountIDSource{Attribute: "uid"} }
}

// sessionJSON is the session resource, decoded.
func sessionJSON(t *testing.T, s *Server) *Session {
	t.Helper()

	w := do(t, s, http.MethodGet, PathSession, "")
	if w.Code != http.StatusOK {
		t.Fatalf("session: %d %s", w.Code, w.Body)
	}

	var out Session
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}

	return &out
}

// TestAccountIDSwitch: switching the attribute on changes the account
// ids and nothing else a client keeps: the user name, the names of the
// accounts, and the ids and states of the objects stay.
func TestAccountIDSwitch(t *testing.T) {
	f := newSharing(t)
	on := newTestServer(t, sharingOpts, func(o *Options) { o.Store = f.store }, withIDs(newUIDDirectory()))

	was, now := sessionJSON(t, f.s), sessionJSON(t, on)

	if was.Username != now.Username || was.State == now.State {
		t.Errorf("user name %q -> %q, state %q -> %q", was.Username, now.Username, was.State, now.State)
	}

	ids := map[string]string{"test": uidTest, "alice": uidAlice, model.PublicNamespace: publicAccountID}
	if len(now.Accounts) != len(ids) || len(was.Accounts) != len(ids) {
		t.Fatalf("accounts %v -> %v", was.Accounts, now.Accounts)
	}

	for before, after := range ids {
		a, b := was.Accounts[before], now.Accounts[after]
		a.AccountCapabilities, b.AccountCapabilities = nil, nil

		if a.Name == "" || !reflect.DeepEqual(a, b) || !validID(after) {
			t.Errorf("%s -> %s: %+v -> %+v", before, after, a, b)
		}
	}

	for c, id := range now.PrimaryAccounts {
		if id != uidTest || was.PrimaryAccounts[c] != "test" {
			t.Errorf("primary account of %s: %q -> %q", c, was.PrimaryAccounts[c], id)
		}
	}

	checkOwner(t, now.Accounts[uidAlice])
}

// checkOwner checks the owner a shared account of alice's names.
func checkOwner(t *testing.T, a Account) {
	t.Helper()

	var owner struct{ AccountIDForPrincipal, PrincipalID string }
	if err := json.Unmarshal(a.AccountCapabilities[CapPrincipalsOwner], &owner); err != nil ||
		owner.AccountIDForPrincipal != uidTest || owner.PrincipalID != "alice" {
		t.Errorf("owner %+v, %v", owner, err)
	}
}

// TestAccountIDSwitchObjects: the ids, states and properties of the
// objects are the same under the new account id.
func TestAccountIDSwitchObjects(t *testing.T) {
	f := newSharing(t)
	own := deliver(t, f.test, "Mine", plainMessage)
	shared := deliver(t, f.alice, "Team", plainMessage)

	on := newTestServer(t, sharingOpts, func(o *Options) { o.Store = f.store }, withIDs(newUIDDirectory()))

	for _, c := range []struct{ method, before, after, args string }{
		{"Email/get", "test", uidTest, `"ids":["` + own.GUID + `"],"properties":["blobId","threadId","mailboxIds","messageId","receivedAt","size"]`},
		{"Email/get", "alice", uidAlice, `"ids":["` + shared.GUID + `"],"properties":["blobId","threadId","mailboxIds","messageId","receivedAt","size"]`},
		{"Mailbox/get", "test", uidTest, `"ids":null`},
		{"Mailbox/get", "alice", uidAlice, `"ids":null`},
		{"Mailbox/get", model.PublicNamespace, publicAccountID, `"ids":null`},
	} {
		a := mailCall(t, f.s, c.method, `{"accountId":"`+c.before+`",`+c.args+`}`)
		b := mailCall(t, on, c.method, `{"accountId":"`+c.after+`",`+c.args+`}`)

		if a["accountId"] != c.before || b["accountId"] != c.after {
			t.Errorf("%s answers for %v and %v", c.method, a["accountId"], b["accountId"])
		}

		if list, _ := a["list"].([]any); len(list) == 0 {
			t.Errorf("%s of %s is empty", c.method, c.before)
		}

		delete(a, "accountId")
		delete(b, "accountId")

		if x, y := mustRaw(a), mustRaw(b); string(x) != string(y) {
			t.Errorf("%s of %s changed:\n%s\n%s", c.method, c.before, x, y)
		}
	}
}

// TestAccountIDOnly: with the attribute the names are no ids any more,
// in method calls and in URLs, and the ids work in both.
func TestAccountIDOnly(t *testing.T) {
	f := newSharing(t, withIDs(newUIDDirectory()))
	m := deliver(t, f.alice, "Team", plainMessage)

	blob, _ := f.mail(t, "Email/get", `{"accountId":"`+uidAlice+`","ids":["`+m.GUID+`"],"properties":["blobId"]}`)["list"].([]any)[0].(map[string]any)["blobId"].(string)

	for _, name := range []string{"test", "alice", model.PublicNamespace, "bob-3", "nobody", "a@b"} {
		if got, res := callAs(t, f.s, "test", `,"`+CapMail+`"`, "Mailbox/get", `{"accountId":"`+name+`"}`); got != "error" || res["type"] != errAccountNotFound {
			t.Errorf("%s: %s %v", name, got, res)
		}
	}

	for id, want := range map[string]int{uidAlice: http.StatusOK, "alice": http.StatusNotFound, uidTest: http.StatusNotFound} {
		if w := do(t, f.s, http.MethodGet, PathDownload+id+"/"+blob+"/m.eml?accept=message/rfc822", ""); w.Code != want {
			t.Errorf("download from %s: %d, want %d", id, w.Code, want)
		}
	}

	for id, want := range map[string]int{uidTest: http.StatusCreated, "test": http.StatusNotFound, uidAlice: http.StatusNotFound} {
		w := do(t, f.s, http.MethodPost, PathUpload+id+"/", "x")
		if w.Code != want {
			t.Errorf("upload to %s: %d, want %d", id, w.Code, want)
		}

		if w.Code == http.StatusCreated && !strings.Contains(w.Body.String(), `"accountId":"`+uidTest+`"`) {
			t.Errorf("upload answers %s", w.Body)
		}
	}

	res := callWith(t, f.s, CapPrincipals, "Principal/query", `{"accountId":"`+uidTest+`","filter":{"accountIds":["`+uidAlice+`"]}}`)
	if ids, _ := res["ids"].([]any); len(ids) != 1 || ids[0] != "alice" {
		t.Errorf("principals with alice's account: %v", res["ids"])
	}
}

// TestAccountIDUnusable: an account whose attribute is missing, no Id,
// ambiguous, reserved or another account's is refused before its store
// is opened, never served under another id.
func TestAccountIDUnusable(t *testing.T) {
	for name, uids := range map[string][]string{
		"missing": nil, "empty": {""}, "no id": {"test@example.org"}, "two": {"a", "b"},
		"reserved": {publicAccountID}, "too long": {strings.Repeat("a", 256)}, "taken": {uidAlice},
	} {
		t.Run(name, func(t *testing.T) {
			d := newUIDDirectory()
			store := &countingStore{Store: memstore.New()}
			s := newTestServer(t, func(o *Options) { o.Store = store }, withIDs(d))

			if _, err := s.ids.of(t.Context(), "alice", accountIDBudget); err != nil {
				t.Fatal(err)
			}

			d.set("test", uids...)

			if w := do(t, s, http.MethodGet, PathSession, ""); w.Code != http.StatusServiceUnavailable {
				t.Errorf("session: %d %s", w.Code, w.Body)
			}

			if n := store.opened.Load(); n != 0 {
				t.Errorf("the store was opened %d times", n)
			}
		})
	}
}

// TestAccountIDColdLookup: a server that never saw an id finds the owner
// among those who share with the user; when it cannot ask, the call
// fails rather than denying the account; an owner the directory does not
// know is left out.
func TestAccountIDColdLookup(t *testing.T) {
	d := newUIDDirectory()
	f := newSharing(t, withIDs(d))
	args := `{"accountId":"` + uidAlice + `","ids":[]}`

	d.setDown(true)

	if got, res := callAs(t, f.s, "test", `,"`+CapMail+`"`, "Email/get", args); got != "error" || res["type"] != errServerFail {
		t.Fatalf("directory down: %s %v", got, res)
	}

	d.setDown(false)

	cold := newTestServer(t, sharingOpts, func(o *Options) { o.Store = f.store }, withIDs(d))
	if res := mailCall(t, cold, "Email/get", args); res["accountId"] != uidAlice {
		t.Fatalf("cold: %v", res)
	}

	// The id is known now, and stays so while the directory is away.
	d.setDown(true)

	cold.ids.now = func() time.Time { return time.Now().Add(2 * accountIDTTL) }

	if _, ok := sessionJSON(t, cold).Accounts[uidAlice]; !ok {
		t.Error("alice's account is gone while the directory is away")
	}

	d.setDown(false)
	d.set("alice")

	d.mu.Lock()
	delete(d.uids, "alice")
	d.mu.Unlock()

	gone := newTestServer(t, sharingOpts, func(o *Options) { o.Store = f.store }, withIDs(d))
	if a := sessionJSON(t, gone).Accounts; len(a) != 2 {
		t.Errorf("accounts with an owner the directory does not know: %v", a)
	}
}

// newIDCache is a cache of ids with a clock, and a lookup that checks the
// id it gives.
func newIDCache(t *testing.T) (*uidDirectory, *accountIDs, *time.Time, func(name, want string) error) {
	t.Helper()

	now := time.Unix(1000, 0)
	d := newUIDDirectory()
	ids := newAccountIDs(AccountIDSource{Attribute: "uid"}, d, slog.New(slog.DiscardHandler))
	ids.now = func() time.Time { return now }

	return d, ids, &now, func(name, want string) error {
		t.Helper()

		id, err := ids.of(t.Context(), name, accountIDBudget)
		if id != want {
			t.Fatalf("id of %s is %q (%v), want %q", name, id, err, want)
		}

		return err
	}
}

// TestAccountIDDirectory: one lookup per lifetime of an id; a failure is
// remembered for a moment, for the account it met only; an id once seen
// is used on.
func TestAccountIDDirectory(t *testing.T) {
	d, ids, now, of := newIDCache(t)

	lookups := func(want int, what string) {
		t.Helper()

		if d.lookups != want {
			t.Errorf("%d lookups for %s, want %d", d.lookups, what, want)
		}

		d.lookups = 0
	}

	_, _ = of("alice", uidAlice), of("alice", uidAlice)

	lookups(1, "one account")

	d.broken = "bob"

	for range 3 {
		if err := of("bob", ""); !errors.Is(err, errIDUnread) || noSuchID(err) {
			t.Errorf("bob: %v", err)
		}
	}

	_ = of("carol", "carol-4")

	lookups(2, "bob and carol")

	*now = now.Add(accountIDPause)
	d.broken = ""
	_ = of("bob", "bob-3")

	lookups(1, "bob again")

	*now = now.Add(accountIDTTL)

	d.setDown(true)

	_, _ = of("alice", uidAlice), of("alice", uidAlice)

	lookups(1, "an id once seen")

	if _, err := ids.of(t.Context(), "test", 0); !errors.Is(err, errIDUnread) {
		t.Errorf("no budget: %v", err)
	}

	lookups(0, "no budget")

	d.setDown(false)

	*now = now.Add(accountIDRetry)
	_ = of("alice", uidAlice)

	lookups(1, "alice after the failure")
}

// TestAccountIDShortTime: hardly any time says nothing about the backend;
// the account is unread, and the next caller asks again.
func TestAccountIDShortTime(t *testing.T) {
	d, ids, _, _ := newIDCache(t)
	d.setDown(true)

	for range 2 {
		if _, err := ids.of(t.Context(), "test", time.Millisecond); !errors.Is(err, errIDUnread) || !ids.unread("test") {
			t.Errorf("a short budget: %v", err)
		}
	}

	if d.lookups != 2 {
		t.Errorf("%d lookups, want 2", d.lookups)
	}
}

// TestAccountIDBound: at the bound a new account displaces some, not all.
func TestAccountIDBound(t *testing.T) {
	_, ids, _, _ := newIDCache(t)

	for i := range maxAccountIDs + 1 {
		ids.claim(fmt.Sprint("u", i), fmt.Sprint("id", i))
	}

	want := maxAccountIDs - maxAccountIDs/10 + 1
	if len(ids.byName) != want || len(ids.byID) != want {
		t.Errorf("%d names and %d ids, want %d", len(ids.byName), len(ids.byID), want)
	}

	ids.claim(fmt.Sprint("u", maxAccountIDs), fmt.Sprint("id", maxAccountIDs))

	if len(ids.byName) != want {
		t.Errorf("an account known already displaced others: %d", len(ids.byName))
	}
}

// TestAccountIDBudget: the lookups of one request take a bounded time in
// all.
func TestAccountIDBudget(t *testing.T) {
	d := newUIDDirectory()
	f := newSharing(t, withIDs(d))
	sess := &session{account: "test", id: uidTest, own: f.test, srv: f.s, views: &views{store: f.store}, log: f.s.o.Log}

	sess.views.lookups = accountIDBudget

	if _, err := sess.idOf("alice"); !errors.Is(err, errIDUnread) || d.lookups != 0 {
		t.Errorf("budget spent: %v, %d lookups", err, d.lookups)
	}

	sess.views.lookups = 0

	if id, err := sess.idOf("alice"); err != nil || id != uidAlice || sess.views.lookups == 0 {
		t.Errorf("%q, %v after %v", id, err, sess.views.lookups)
	}
}

// TestAccountIDOutage: while the id of an owner cannot be read, the
// session has another state, the one the API responses carry as well, so
// that a client fetches it again when that is of use only; a download
// answers 503.
func TestAccountIDOutage(t *testing.T) {
	d := newUIDDirectory()
	f := newSharing(t, withIDs(d))
	d.broken = "alice"

	apiState := func() string {
		t.Helper()

		var res struct{ SessionState string }
		if err := json.Unmarshal(do(t, f.s, http.MethodPost, PathAPI,
			`{"using":["`+CapCore+`"],"methodCalls":[["Core/echo",{},"0"]]}`).Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}

		return res.SessionState
	}

	short := sessionJSON(t, f.s)
	if len(short.Accounts) != 2 || apiState() != short.State {
		t.Errorf("accounts %v, state %q, API %q", short.Accounts, short.State, apiState())
	}

	// Nothing asked for the account since: the client is made to.
	f.s.ids.now = func() time.Time { return time.Now().Add(accountIDPause + accountIDUnread) }

	if apiState() == short.State {
		t.Error("the API responses still carry the state of the short session")
	}

	f.s.ids.now = time.Now

	if w := do(t, f.s, http.MethodGet, PathDownload+uidAlice+"/Gx/m.eml?accept=message/rfc822", ""); w.Code != http.StatusServiceUnavailable ||
		w.Header().Get("Retry-After") == "" {
		t.Errorf("download: %d %v", w.Code, w.Header())
	}

	d.broken = ""
	f.s.ids.now = func() time.Time { return time.Now().Add(accountIDPause) }

	whole := sessionJSON(t, f.s)
	if len(whole.Accounts) != 3 || whole.State == short.State || apiState() != whole.State {
		t.Errorf("accounts %v, state %q after %q", whole.Accounts, whole.State, short.State)
	}
}

// TestAccountIDFarOwner: an account the session lists is found by its id,
// however many owners before it the session passes over.
func TestAccountIDFarOwner(t *testing.T) {
	d := newUIDDirectory()
	f := newSharing(t, withIDs(d))

	if err := f.bob.SetACL("Everyone", "test", "lr"); err != nil {
		t.Fatal(err)
	}

	d.set("alice", "not an id")

	one := func(o *Options) { o.Store = f.store; o.Sharing.MaxAccounts = 1 }

	if a := sessionJSON(t, newTestServer(t, sharingOpts, one, withIDs(d))).Accounts; a["bob-3"].Name == "" {
		t.Fatalf("accounts %v", a)
	}

	cold := newTestServer(t, sharingOpts, one, withIDs(d))
	if res := mailCall(t, cold, "Mailbox/get", `{"accountId":"bob-3"}`); res["accountId"] != "bob-3" {
		t.Errorf("%v", res)
	}
}

// TestAccountIDPushOutage: a follower does not take an account for gone
// whose id it cannot read, and finds it once it can.
func TestAccountIDPushOutage(t *testing.T) {
	d := newUIDDirectory()
	f := newSharing(t, withIDs(d))
	ids := f.s.ids
	now := time.Now()
	ids.now = func() time.Time { return now }

	sess := &session{account: "test", id: uidTest, user: f.test, own: f.test, srv: f.s, views: &views{store: f.store}, log: f.s.o.Log}
	defer sess.views.close()

	sp := newSharedPush(f.s, sess, newWatchHub(f.store, 9, f.s.o.Log), 9)
	defer sp.close()

	saved := sp.all()

	// The id is forgotten and cannot be read when the accounts are read
	// again.
	ids.forget("alice")

	d.broken = "alice"
	sp.fp = ""

	if got := sp.check(true); len(got) != 0 || sp.accts[uidAlice] == nil || !sp.unread.any() {
		t.Errorf("reported %v, following %v", got, sp.accts)
	}

	// A follower that starts now does not know the account.
	late := newSharedPush(f.s, sess, sp.hub, 9)
	defer late.close()

	fo := &follow{shared: late, named: true, unsettled: map[string]map[string]string{uidAlice: saved[uidAlice], "left": {typeEmail: "1"},
		"alice": {typeEmail: "1"}}} // from before the switch

	if got := changedStates(saved, late.all()); len(got) != 0 || late.accts[uidAlice] != nil || fo.settle() != nil {
		t.Errorf("a new follower reports %v, following %v", got, late.accts)
	}

	d.broken = ""
	now = now.Add(accountIDPause)

	if got := late.check(true); got[uidAlice][typeEmail] == "" || late.unread.any() {
		t.Errorf("the account came back with %v", got)
	}

	checkUnsettled(t, fo)

	if got := sp.check(true); len(got) != 0 || sp.unread.any() {
		t.Errorf("reported %v", got)
	}

	checkGone(t, f, d, sp)
}

// checkUnsettled: with every account read, it can be told which one went
// meanwhile, once.
func checkUnsettled(t *testing.T, fo *follow) {
	t.Helper()

	// A watcher that ends before that leaves them to the next one.
	if got := fo.states(); got["left"][typeEmail] != "1" || got["alice"][typeEmail] != "1" ||
		got[uidAlice][typeEmail] != fo.shared.all()[uidAlice][typeEmail] {
		t.Errorf("states to save: %v", got)
	}

	if got := fo.settle(); len(got) != 1 || got["left"][typeEmail] != stateRevoked || fo.settle() != nil {
		t.Errorf("settled with %v", got)
	}

	if got := fo.states(); got["left"] != nil || fo.leftOver() {
		t.Errorf("states to save once settled: %v", got)
	}

	// With every id from the backend, one that reads like the name of an
	// account that stays is still the id of one that went.
	fo.named, fo.unsettled = false, map[string]map[string]string{"alice": {typeEmail: "1"}}

	if !fo.leftOver() {
		t.Error("nothing left over")
	}

	if got := fo.settle(); len(got) != 1 || got["alice"][typeEmail] != stateRevoked {
		t.Errorf("settled ids with %v", got)
	}
}

// checkGone: an account that went is still reported as revoked.
func checkGone(t *testing.T, f *sharing, d *uidDirectory, sp *sharedPush) {
	t.Helper()

	if err := f.alice.SetACL("Team", "test", ""); err != nil {
		t.Fatal(err)
	}

	d.set("alice", "not an id")
	f.s.ids.forget("alice")

	sp.fp = ""

	if got := sp.check(true); got[uidAlice][typeEmail] != stateRevoked {
		t.Errorf("an account that went: %v", got)
	}
}

// TestAccountIDPushOldKeys: the backlog of a subscription names no
// account by an id from before the switch.
func TestAccountIDPushOldKeys(t *testing.T) {
	f := newSharing(t, withIDs(newUIDDirectory()))

	sess := &session{account: "test", id: uidTest, user: f.test, own: f.test, srv: f.s, views: &views{store: f.store}, log: f.s.o.Log}
	defer sess.views.close()

	fo := &follow{shared: newSharedPush(f.s, sess, nil, 0), digest: "new", ack: map[string]pushAck{"p": {Digest: "old"}}}
	defer fo.shared.close()

	fo.rebuildPending(f.test, []*pushRecord{{ID: "p"}}, map[string]map[string]string{
		"test": {typeShareNotification: "1"}, "alice": {typeEmail: "2"}, uidAlice: {typeEmail: "3"}})

	if got := fo.pending["p"]; len(got) != 1 || got[uidAlice][typeEmail] != "3" {
		t.Errorf("backlog %v", got)
	}
}

// TestAccountIDTaken: an id belongs to one account; a rename takes it
// along.
func TestAccountIDTaken(t *testing.T) {
	d, ids, now, of := newIDCache(t)

	_ = of("alice", uidAlice)

	// Two accounts with one id.
	d.set("carol", uidAlice)

	if err := of("carol", ""); !errors.Is(err, errNoAccountID) {
		t.Errorf("a second account with the id: %v", err)
	}

	_ = of("alice", uidAlice)

	// alice is renamed to carol: the new name gets the id.
	d.mu.Lock()
	delete(d.uids, "alice")
	d.mu.Unlock()

	*now = now.Add(accountIDRetry)
	_ = of("carol", uidAlice)

	if name, _ := ids.holder(uidAlice); name != "carol" {
		t.Errorf("the id belongs to %q", name)
	}

	if err := of("alice", ""); !errors.Is(err, auth.ErrInvalid) {
		t.Errorf("the old name: %v", err)
	}
}

// TestAccountIDNotices: a share notification names the owner's account
// id, also in a filter; an owner that is gone gets an id of no account.
func TestAccountIDNotices(t *testing.T) {
	d := newUIDDirectory()
	f := newSharing(t, withIDs(d))
	l := &sharenotice.Log{Notices: []sharenotice.Notice{{ID: "1", Owner: "alice", Name: "Team"}, {ID: "2", Owner: "left", Name: "Old"}}}
	sess := &session{account: "test", id: uidTest, srv: f.s, log: f.s.o.Log}

	for i, want := range []string{uidAlice, "_gone-"} {
		o, merr := noticeObject(sess, &l.Notices[i], nil)
		if merr != nil {
			t.Fatal(merr)
		}

		if id, _ := o[propObjectAccountID].(string); !strings.HasPrefix(id, want) || !validID(id) {
			t.Errorf("notice of %s names %q", l.Notices[i].Owner, id)
		}
	}

	id := uidAlice
	filter := &noticeFilter{ObjectAccountID: &id}

	ids, merr := noticeAccountIDs(sess, l, filter)
	if merr != nil {
		t.Fatal(merr)
	}

	if got := matchNotices(l, filter, ids, false); len(got) != 1 || got[0] != "1" {
		t.Errorf("notices of alice's account: %v", got)
	}
}

// TestAccountIDPush: the event source and the push worker name accounts
// by their ids.
func TestAccountIDPush(t *testing.T) {
	fake := &fakePushService{status: http.StatusCreated}
	ps := httptest.NewTLSServer(fake)

	defer ps.Close()

	sender, vapid := testSender(t)
	kv := memstore.NewAdminKV()
	d := newUIDDirectory()

	f, hs := sharingPush(t, withIDs(d), func(o *Options) {
		o.Push.KV, o.Push.VAPIDPublicKey, o.Push.AllowInternalURLs = kv, vapid, true
	})

	res := mailCall(t, f.s, "PushSubscription/set",
		`{"create":{"p":{"deviceClientId":"dev","url":"`+ps.URL+`/x","types":["Email"]}}}`)
	id, _ := res["created"].(map[string]any)["p"].(map[string]any)[propID].(string)
	mailCall(t, f.s, "PushSubscription/set", `{"update":{"`+id+`":{"verificationCode":"`+storedCode(t, kv, id)+`"}}}`)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		_ = RunPushWorker(ctx, WorkerOptions{Store: f.store, KV: kv, Sender: sender, Instance: "w1", VAPIDPublicKey: vapid,
			AccountID: AccountIDSource{Attribute: "uid"}, Directory: d,
			Sharing: f.s.o.Sharing, Scan: 50 * time.Millisecond, Verify: 20 * time.Millisecond,
			Poll: 50 * time.Millisecond, Coalesce: 10 * time.Millisecond})
	}()

	defer func() { cancel(); <-done }()

	resp, r := openEvents(t, hs.URL, "types=*&closeafter=no&ping=0", "")
	defer func() { _ = resp.Body.Close() }()

	time.Sleep(200 * time.Millisecond) // the worker follows the account

	for _, c := range []struct {
		u       model.User
		box, id string
	}{{f.alice, "Team", uidAlice}, {f.test, "Mine", uidTest}} {
		n := len(fake.got())

		deliver(t, c.u, c.box, plainMessage)

		if _, sc := nextChange(t, r); len(sc.Changed) != 1 || sc.Changed[c.id][typeEmail] == "" {
			t.Errorf("event for %s: %+v", c.box, sc.Changed)
		}

		waitFor(t, "the push", func() bool { return len(fake.got()) > n })

		var sc stateChange
		if err := json.Unmarshal([]byte(fake.got()[n]), &sc); err != nil {
			t.Fatal(err)
		}

		if len(sc.Changed) != 1 || sc.Changed[c.id][typeEmail] == "" {
			t.Errorf("push for %s: %+v", c.box, sc.Changed)
		}
	}
}

// TestAccountIDSource: the id is the attribute the backend names as the
// unique user id. The configured one counts when the backend names none,
// and also when it names one but the installation did not ask for that. A
// named attribute without a value is not replaced by the configured one.
func TestAccountIDSource(t *testing.T) {
	res := func(field string) *auth.Result {
		return &auth.Result{Account: "alice", UniqueUserIDField: field, Attributes: map[string][]string{"uid": {"u-1"}, "entryUUID": {"e-1"}}}
	}

	for _, c := range []struct {
		source AccountIDSource
		field  string
		want   string // "" for no id
	}{
		{AccountIDSource{}, "uid", "alice"},
		{AccountIDSource{Unique: true}, "uid", "u-1"},
		{AccountIDSource{Unique: true}, "UID", "u-1"},
		{AccountIDSource{Unique: true}, "", ""},
		{AccountIDSource{Unique: true, Attribute: "entryUUID"}, "uid", "u-1"},
		{AccountIDSource{Unique: true, Attribute: "entryUUID"}, "", "e-1"},
		{AccountIDSource{Unique: true, Attribute: "entryUUID"}, "absent", ""},
		{AccountIDSource{Attribute: "entryUUID"}, "uid", "e-1"},
	} {
		got, err := newAccountIDs(c.source, newUIDDirectory(), slog.New(slog.DiscardHandler)).fromResult(context.Background(), res(c.field))
		if got != c.want || errors.Is(err, errNoAccountID) != (c.want == "") {
			t.Errorf("%+v with %q named: %q %v, want %q", c.source, c.field, got, err, c.want)
		}
	}
}

// TestAccountIDNamedByBackend: changing from the configured attribute to
// the one the backend names keeps every id a client sees when both are the
// same attribute, before and after the backend starts to name it; without
// any name there is no session.
func TestAccountIDNamedByBackend(t *testing.T) {
	f := newSharing(t)
	d := newUIDDirectory()
	server := func(source AccountIDSource) *Server {
		return newTestServer(t, sharingOpts, func(o *Options) { o.Store, o.Auth, o.AccountID = f.store, d, source })
	}

	was := sessionJSON(t, server(AccountIDSource{Attribute: "uid"}))
	both := server(AccountIDSource{Unique: true, Attribute: "uid"})

	if now := sessionJSON(t, both); !reflect.DeepEqual(was, now) {
		t.Errorf("session before the backend names the attribute: %+v -> %+v", was, now)
	}

	if w := do(t, server(AccountIDSource{Unique: true}), http.MethodGet, PathSession, ""); w.Code != http.StatusServiceUnavailable {
		t.Errorf("session without a named attribute: %d", w.Code)
	}

	d.names = "uid"

	for _, s := range []*Server{both, server(AccountIDSource{Unique: true})} {
		if now := sessionJSON(t, s); !reflect.DeepEqual(was, now) {
			t.Errorf("session with the named attribute: %+v -> %+v", was, now)
		}
	}
}

// TestAccountIDTakenAtOnce: of two accounts with one id that log in at the
// same time, one is refused.
func TestAccountIDTakenAtOnce(t *testing.T) {
	for range 200 {
		d, ids, _, _ := newIDCache(t)
		d.set("carol", uidAlice)

		var (
			wg      sync.WaitGroup
			refused atomic.Int32
		)

		for _, name := range []string{"alice", "carol"} {
			wg.Go(func() {
				if _, err := ids.fromResult(t.Context(), d.result(name)); errors.Is(err, errNoAccountID) {
					refused.Add(1)
				}
			})
		}

		wg.Wait()

		if n := refused.Load(); n == 0 {
			t.Fatal("both accounts got the id")
		}
	}
}

// TestAccountIDMoved: a request under an id that the owner no longer has
// does not reach the owner's account, also when the id was known here; it
// reaches the account that has it now.
func TestAccountIDMoved(t *testing.T) {
	d := newUIDDirectory()
	f := newSharing(t, withIDs(d))
	now := time.Now()
	f.s.ids.now = func() time.Time { return now }

	call := func(id string) (string, map[string]any) {
		return callAs(t, f.s, "test", `,"`+CapMail+`"`, "Mailbox/get", `{"accountId":"`+id+`"}`)
	}

	if got, res := call(uidAlice); got == "error" {
		t.Fatalf("alice's account: %v", res)
	}

	d.set("alice", "alice-new")

	now = now.Add(2 * accountIDTTL)

	if got, res := call(uidAlice); got != "error" || res["type"] != errAccountNotFound {
		t.Errorf("the id alice had: %s %v", got, res)
	}

	if got, res := call("alice-new"); got == "error" || res["accountId"] != "alice-new" {
		t.Errorf("the id alice has: %s %v", got, res)
	}

	// bob, who shares with the user too, gets the id alice had.
	if err := f.bob.SetACL("Everyone", "test", "lr"); err != nil {
		t.Fatal(err)
	}

	d.set("bob", uidAlice)
	f.s.ids.forget("bob")

	got, res := call(uidAlice)
	if list, _ := res["list"].([]any); got == "error" || len(list) != 1 || list[0].(map[string]any)["name"] != "Everyone" {
		t.Errorf("the id that is bob's now: %s %v", got, res)
	}
}

// TestAccountIDSettledOnce: a watcher that finds an account gone reports
// it and asks for one save, and so does one whose record does not say that
// it holds ids; one that finds nothing new asks for none.
func TestAccountIDSettledOnce(t *testing.T) {
	f := newSharing(t, withIDs(newUIDDirectory()))
	w := &worker{srv: f.s, o: WorkerOptions{Store: f.store, Log: f.s.o.Log}}

	sess := &session{account: "test", id: uidTest, user: f.test, own: f.test, srv: f.s, views: &views{store: f.store}, log: f.s.o.Log}
	defer sess.views.close()

	sp := newSharedPush(f.s, sess, nil, 0)
	defer sp.close()

	last, err := f.test.AccountState()
	if err != nil {
		t.Fatal(err)
	}

	for name, save := range map[string]bool{"account gone": true, "unmarked": true, "nothing new": false} {
		fo := &follow{shared: sp, named: name == "unmarked", last: last, digest: sp.digest(), unsettled: sp.all(), views: sess.views}
		if name == "account gone" {
			fo.unsettled["left"] = map[string]string{typeEmail: "1"}
		}

		svc := &partitionService{}

		if res := w.pushChanges(t.Context(), f.test, "test", fo, true, svc, time.Now()); res.moved != save {
			t.Errorf("%s: moved %v", name, res.moved)
		}

		if res := w.pushChanges(t.Context(), f.test, "test", fo, true, svc, time.Now()); res.moved || fo.states()["left"] != nil {
			t.Errorf("%s: the second round moved %v, states %v", name, res.moved, fo.states())
		}
	}
}
