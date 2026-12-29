package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"shardpost/internal/memstore"
	"shardpost/internal/model"
	"shardpost/internal/sendqueue"
)

func dirEntry(t *testing.T, store *memstore.Store, account string) (model.AccountEntry, bool) {
	t.Helper()

	ix, release, _ := store.AccountIndex()
	defer release()

	e, ok, err := model.GetAccountEntry(ix, account)
	if err != nil {
		t.Fatal(err)
	}

	return e, ok
}

// TestPurgeRemovesDirectoryEntry: after a purge the account has neither
// registry nor directory entry; the name is free again.
func TestPurgeRemovesDirectoryEntry(t *testing.T) {
	m, store := kindsSetup(t)

	if _, ok := dirEntry(t, store, "alice"); !ok {
		t.Fatal("alice not registered")
	}

	writeAccountRecords(t, m, "alice", "bob")

	_, j := planAndApply(t, m, KindPurge, "alice", nil)

	var cp purgeCheckpoint
	if err := json.Unmarshal(j.Checkpoint, &cp); err != nil || cp.Phase != 6 {
		t.Fatalf("checkpoint %+v %v", cp, err)
	}

	// The admin records of alice are gone, bob's stay.
	checkAccountRecords(t, m, map[string]error{"alice": model.ErrNotFound, "bob": nil})

	if _, ok := dirEntry(t, store, "alice"); ok {
		t.Fatal("entry kept after the purge")
	}

	if ok, _ := store.HasRegistry("alice"); ok {
		t.Fatal("registry kept after the purge")
	}

	if _, ok := dirEntry(t, store, "bob"); !ok {
		t.Fatal("bob lost his entry")
	}
}

// writeAccountRecords writes the admin store records of the accounts.
func writeAccountRecords(t *testing.T, m *Manager, accounts ...string) {
	t.Helper()

	for _, account := range accounts {
		for _, key := range model.AccountRecordKeys(account) {
			if err := m.st.kv.Update(key, func([]byte) ([]byte, error) { return []byte("{}"), nil }); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// checkAccountRecords checks the reads of the accounts' admin store
// records against want (nil: present).
func checkAccountRecords(t *testing.T, m *Manager, want map[string]error) {
	t.Helper()

	for account, w := range want {
		for _, key := range model.AccountRecordKeys(account) {
			if _, err := m.st.kv.Get(key); !errors.Is(err, w) {
				t.Errorf("%s: %v, want %v", key, err, w)
			}
		}
	}
}

// submitPurge plans and submits a purge of account without running it.
func submitPurge(t *testing.T, m *Manager, account string) *Job {
	t.Helper()

	k, _ := m.Kind(KindPurge)

	p, err := m.CreatePlan(context.Background(), k, account, nil, "tester", nil)
	if err != nil {
		t.Fatal(err)
	}

	j, _, err := m.Submit(k, account, nil, p.ID, "tester", "")
	if err != nil {
		t.Fatal(err)
	}

	return j
}

// purgeAndDie lets server m claim the purge job, take the lock, mark the
// account, delete its namespace, checkpoint phase and die.
func purgeAndDie(t *testing.T, m *Manager, store *memstore.Store, j *Job, phase int) {
	t.Helper()

	claimed, gen, err := m.claim(j.ID, nil)
	if err != nil {
		t.Fatal(err)
	}

	u, _ := store.User(j.Account)
	stale := &Run{Job: claimed, m: m, gen: gen, User: u, Env: m.env}

	if err := lockAccount(u, j.ID, time.Minute); err != nil {
		t.Fatal(err)
	}

	if err := purgeObjects(stale, purgeSummary{}, &purgeCheckpoint{}); err != nil {
		t.Fatal(err)
	}

	if err := stale.Checkpoint(purgeCheckpoint{Phase: phase}); err != nil {
		t.Fatal(err)
	}

	if _, err := m.st.updateJob(j.ID, func(cur *Job) error { cur.Lease.Until = time.Now().Add(-time.Second); return nil }); err != nil {
		t.Fatal(err)
	}
}

// TestPurgeRestartAfterRegistryDeleted: a server dies after it deleted
// the registry. The successor's maintenance lock creates an empty
// registry again (its own session passes the purging state); the last
// phase deletes it and the entry, so no ghost account stays. Until then,
// late writers are refused.
func TestPurgeRestartAfterRegistryDeleted(t *testing.T) {
	// Before and after the checkpoint of purgeObjects.
	for name, phase := range map[string]int{"before checkpoint": 3, "after checkpoint": 4} {
		t.Run(name, func(t *testing.T) {
			store, kv := memstore.New(), memstore.NewAdminKV()
			alice, _ := store.User("alice")
			_ = alice.EnsureMailbox("INBOX", nil)

			a := newTestManager(kv, store, "pod-a", Kinds(time.Hour)...)
			j := submitPurge(t, a, "alice")
			purgeAndDie(t, a, store, j, phase)

			if e, ok := dirEntry(t, store, "alice"); !ok || e.State != model.AccountPurging || e.Session != lockSession(j.ID) {
				t.Fatalf("entry %+v %v", e, ok)
			}

			late, _ := store.User("alice")
			if _, err := late.BeginDelivery(); !errors.Is(err, model.ErrImportLocked) {
				t.Fatalf("late delivery: %v", err)
			}

			b := newTestManager(kv, store, "pod-b", Kinds(time.Hour)...)
			runManager(t, b)

			if done := waitState(t, b, j.ID, StateSucceeded); done.Lease.Owner != "pod-b" {
				t.Fatalf("%+v", done)
			}

			if ok, _ := store.HasRegistry("alice"); ok {
				t.Fatal("ghost registry after the restarted purge")
			}

			if _, ok := dirEntry(t, store, "alice"); ok {
				t.Fatal("entry kept after the restarted purge")
			}
		})
	}
}

// expectRepair repairs the account and checks the action.
func expectRepair(t *testing.T, kv model.AdminKV, store *memstore.Store, account, want string) {
	t.Helper()

	rep, err := RepairAccountEntry(kv, store, account)
	if err != nil || rep.Action != want {
		t.Fatalf("%s: %+v %v, want %s", account, rep, err, want)
	}
}

// TestRepairAfterFailedPurge: an entry left purging by a purge that no
// longer runs is removed without registry and activated with one; while
// the purge runs, it stays.
func TestRepairAfterFailedPurge(t *testing.T) {
	store, kv := memstore.New(), memstore.NewAdminKV()
	m := newTestManager(kv, store, "pod-a", Kinds(time.Hour)...)

	for _, name := range []string{"gone", "back"} {
		u, _ := store.User(name)
		_ = u.EnsureMailbox("INBOX", nil)
	}

	j := submitPurge(t, m, "gone")
	session := lockSession(j.ID)

	gone, _ := store.User("gone")
	_ = gone.(model.DirectoryPurger).MarkPurging(session)
	_, _ = gone.(model.NamespacePurger).PurgeNamespace(func() error { return nil })

	back, _ := store.User("back")
	_ = back.(model.DirectoryPurger).MarkPurging(session)

	// The job is queued: a purge still runs.
	expectRepair(t, kv, store, "gone", model.RepairRunning)
	expectRepair(t, kv, store, "back", model.RepairRunning)

	if _, err := m.st.updateJob(j.ID, func(cur *Job) error { cur.State = StateFailed; return nil }); err != nil {
		t.Fatal(err)
	}

	expectRepair(t, kv, store, "gone", model.RepairRemoved)

	if _, ok := dirEntry(t, store, "gone"); ok {
		t.Fatal("entry of gone kept")
	}

	expectRepair(t, kv, store, "back", model.RepairActivated)

	if e, ok := dirEntry(t, store, "back"); !ok || e.State != model.AccountActive {
		t.Fatalf("back: %+v %v", e, ok)
	}

	expectRepair(t, kv, store, "back", model.RepairNone)
}

// TestSecondPurgeFailsFastWhenLeftPurging: a purge that ended after it
// deleted the registry leaves the account purging; another exclusive
// job cannot take the lock and says what to do instead of waiting.
func TestSecondPurgeFailsFastWhenLeftPurging(t *testing.T) {
	store, kv := memstore.New(), memstore.NewAdminKV()
	alice, _ := store.User("alice")
	_ = alice.EnsureMailbox("INBOX", nil)

	m := newTestManager(kv, store, "pod-a", Kinds(time.Hour)...)
	first := submitPurge(t, m, "alice")
	purgeAndDie(t, m, store, first, 4)

	if _, err := m.st.updateJob(first.ID, func(cur *Job) error { cur.State = StateFailed; return nil }); err != nil {
		t.Fatal(err)
	}

	k := &stepKind{name: "lock", exclusive: true, steps: 1}
	m2 := newTestManager(kv, store, "pod-b", k)
	j, _, _ := m2.Submit(k, "alice", nil, "", "tester", "")
	runManager(t, m2)

	done := waitState(t, m2, j.ID, StateFailed)
	if len(done.Errors) == 0 || done.Errors[0] != ErrLeftPurging.Error() {
		t.Fatalf("errors %v", done.Errors)
	}
}

func TestPurgeRunning(t *testing.T) {
	kv := memstore.NewAdminKV()

	for session, want := range map[string]bool{"": false, "import-1": false, "job-unknown": false} {
		if got, err := PurgeRunning(kv, session); err != nil || got != want {
			t.Errorf("%q: %v %v", session, got, err)
		}
	}
}

// TestPurgeRemovesSubmissions: a purge removes the account's delayed
// submissions (record, queue entry, copy) and leaves other accounts'.
func TestPurgeRemovesSubmissions(t *testing.T) {
	m, store := kindsSetup(t)

	q, err := sendqueue.New(sendqueue.Options{KV: memstore.NewAdminKV(), Accounts: store})
	if err != nil {
		t.Fatal(err)
	}

	m.env.Submissions = &purgeOrder{q: q, store: store}

	ids := map[string]string{"alice": "S0a", "bob": "S0b"}

	for account, id := range ids {
		u, _ := store.User(account)

		if _, err := q.Schedule(u, sendqueue.Spec{Account: account, ID: id, Release: time.Now().Add(time.Hour),
			MailFrom: account, RcptTo: []string{"x@example.net"}, Raw: []byte("x\r\n")}); err != nil {
			t.Fatal(err)
		}
	}

	planAndApply(t, m, KindPurge, "alice", nil)

	if _, err := q.Get("alice", ids["alice"]); !errors.Is(err, sendqueue.ErrNotFound) {
		t.Errorf("alice's submission left: %v", err)
	}

	if po := m.env.Submissions.(*purgeOrder); po.state != model.AccountPurging {
		t.Errorf("the queue records were removed while the directory entry was %q, not purging", po.state)
	}

	if list, err := q.List("bob"); err != nil || len(list) != 1 {
		t.Errorf("bob's submissions %d %v", len(list), err)
	}

	u, _ := store.User("alice")
	if copies, _ := u.(model.SubmissionCopies).SubmissionCopies(); len(copies) != 0 {
		t.Errorf("alice's copies left: %d", len(copies))
	}
}

// purgeOrder records the directory state of the account when the purge
// removes its delayed submissions.
type purgeOrder struct {
	q     *sendqueue.Service
	store *memstore.Store
	state string
}

func (p *purgeOrder) PurgeAccount(u model.User, account string) (int, error) {
	ix, release, err := p.store.AccountIndex()
	if err != nil {
		return 0, err
	}

	e, _, err := model.GetAccountEntry(ix, account)

	release()

	if err != nil {
		return 0, err
	}

	p.state = e.State

	return p.q.PurgeAccount(u, account)
}

// waiting records whose waiting messages a purge removed.
type waiting []string

func (w *waiting) PurgeAccount(account string) (int, error) {
	*w = append(*w, account)

	return 2, nil
}

// TestPurgeRemovesCalendarMessages: a purge removes what waits for the
// calendar server.
func TestPurgeRemovesCalendarMessages(t *testing.T) {
	m, _ := kindsSetup(t)
	w := &waiting{}
	m.env.Calendar = w

	planAndApply(t, m, KindPurge, "alice", nil)

	if len(*w) != 1 || (*w)[0] != "alice" {
		t.Errorf("%q", *w)
	}
}
