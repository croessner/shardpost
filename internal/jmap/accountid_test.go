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
	// temporarily.
	uids    map[string][]string
	down    bool
	lookups int
}

func (d *uidDirectory) result(name string) *auth.Result {
	d.mu.Lock()
	defer d.mu.Unlock()

	return &auth.Result{Account: name, Attributes: map[string][]string{"UID": d.uids[name]}}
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
	down, uids := d.down, d.uids[name]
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
	return func(o *Options) { o.Auth, o.AccountIDAttribute = d, "uid" }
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

			if _, err := s.ids.of(t.Context(), "alice"); err != nil {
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
	ids := newAccountIDs("uid", d, slog.New(slog.DiscardHandler))
	ids.now = func() time.Time { return now }

	return d, ids, &now, func(name, want string) error {
		t.Helper()

		id, err := ids.of(t.Context(), name)
		if id != want {
			t.Fatalf("id of %s is %q (%v), want %q", name, id, err, want)
		}

		return err
	}
}

// TestAccountIDDirectory: one lookup per lifetime of an id, and a pause
// after a failure.
func TestAccountIDDirectory(t *testing.T) {
	d, _, now, of := newIDCache(t)

	_, _ = of("alice", uidAlice), of("alice", uidAlice)

	if d.lookups != 1 {
		t.Errorf("%d lookups for one account", d.lookups)
	}

	// A backend that does not answer is asked once.
	d.setDown(true)

	n := d.lookups

	for _, name := range []string{"bob", "carol", "test"} {
		if err := of(name, ""); noSuchID(err) || err == nil {
			t.Errorf("%s while down: %v", name, err)
		}
	}

	if d.lookups != n+1 {
		t.Errorf("%d lookups while down", d.lookups-n)
	}

	d.setDown(false)

	*now = now.Add(directoryPause)
	_ = of("bob", "bob-3")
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
			AccountIDAttribute: "uid", Directory: d,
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
