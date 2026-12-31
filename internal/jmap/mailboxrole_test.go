package jmap

import (
	"slices"
	"testing"

	"shardpost/internal/memstore"
	"shardpost/internal/model"
)

// roleFixture is an account with three mailboxes marked \Junk, which IMAP
// allows (RFC 6154), and one marked \Archive.
func roleFixture(t *testing.T) (*Server, model.User) {
	t.Helper()

	store := memstore.New()

	u, err := store.User("test")
	if err != nil {
		t.Fatal(err)
	}

	withMailboxes(u)

	for _, name := range []string{"Spam", "Junk", "Unwanted"} {
		if err := u.CreateMailbox(name, []string{`\Junk`}); err != nil {
			t.Fatal(err)
		}
	}

	return newTestServer(t, func(o *Options) { o.Store = store }), u
}

// roleState is the state of the mailboxes, and holders the names of those
// that have the role.
func roleState(t *testing.T, s *Server, role string) (state string, holders []string, ids map[string]string) {
	t.Helper()

	res := mailCall(t, s, "Mailbox/get", `{"accountId":"test","properties":["name","role"]}`)
	ids = map[string]string{}

	for name, mb := range objects(t, res) {
		ids[name], _ = mb[propID].(string)

		if mb[propRole] == role {
			holders = append(holders, name)
		}
	}

	return res["state"].(string), holders, ids
}

// idsIn is one of the lists of a /changes response.
func idsIn(res map[string]any, key string) []string {
	list, _ := res[key].([]any)
	out := make([]string, 0, len(list))

	for _, v := range list {
		id, _ := v.(string)
		out = append(out, id)
	}

	return out
}

// TestMailboxRoleIsHeldOnce: an account has one mailbox per role (RFC
// 8621 2), whatever IMAP marked, and get and query agree on which.
func TestMailboxRoleIsHeldOnce(t *testing.T) {
	s, _ := roleFixture(t)

	_, holders, ids := roleState(t, s, "junk")
	if !slices.Equal(holders, []string{"Junk"}) {
		t.Fatalf("the role is held by %v, want the first by name alone", holders)
	}

	res := mailCall(t, s, "Mailbox/query", `{"accountId":"test","filter":{"role":"junk"}}`)
	if got := idsIn(res, "ids"); !slices.Equal(got, []string{ids["Junk"]}) {
		t.Errorf("the query for the role gave %v, want %s", got, ids["Junk"])
	}

	res = mailCall(t, s, "Mailbox/query", `{"accountId":"test","filter":{"hasAnyRole":false}}`)
	for _, name := range []string{"Spam", "Unwanted"} {
		if !slices.Contains(idsIn(res, "ids"), ids[name]) {
			t.Errorf("%s is not among the mailboxes without a role", name)
		}
	}
}

// TestMailboxChangesReportsAPassedRole: a role that passes to another
// mailbox is a change of that mailbox, though nothing wrote it.
func TestMailboxChangesReportsAPassedRole(t *testing.T) {
	cases := map[string]struct {
		change func(model.User) error
		holder string
	}{
		"deleted":      {func(u model.User) error { return u.DeleteMailbox("Junk") }, "Spam"},
		"renamed away": {func(u model.User) error { return u.RenameMailbox("Junk", "Zzz") }, "Spam"},
		"renamed to the front": {func(u model.User) error {
			return u.RenameMailbox("Unwanted", "Bulk")
		}, "Bulk"},
		"created in front": {func(u model.User) error {
			return u.CreateMailbox("Bulk", []string{`\Junk`})
		}, "Bulk"},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s, u := roleFixture(t)
			state, before, ids := roleState(t, s, "junk")

			if err := c.change(u); err != nil {
				t.Fatal(err)
			}

			_, after, now := roleState(t, s, "junk")
			if !slices.Equal(after, []string{c.holder}) {
				t.Fatalf("the role is held by %v, want %s", after, c.holder)
			}

			res := mailCall(t, s, "Mailbox/changes", `{"accountId":"test","sinceState":"`+state+`"}`)
			told := slices.Concat(idsIn(res, "created"), idsIn(res, "updated"), idsIn(res, "destroyed"))

			for _, id := range []string{ids[before[0]], now[c.holder]} {
				if !slices.Contains(told, id) {
					t.Errorf("the client is not told of %s: %v", id, res)
				}
			}

			if res["updatedProperties"] != nil {
				t.Errorf("updatedProperties is %v, want null", res["updatedProperties"])
			}
		})
	}
}

// TestMailboxSetKeepsTheStateWhenARolePasses: the response of a /set
// names only the mailboxes of the call. When it passed a role to another
// one, the client must not take a state that already covers that.
func TestMailboxSetKeepsTheStateWhenARolePasses(t *testing.T) {
	s, _ := roleFixture(t)
	state, _, ids := roleState(t, s, "junk")

	res := mailCall(t, s, "Mailbox/set", `{"accountId":"test","destroy":["`+ids["Unwanted"]+`"]}`)
	if res["newState"] == state {
		t.Error("the state stayed though no role passed")
	}

	state, _, _ = roleState(t, s, "junk")

	res = mailCall(t, s, "Mailbox/set", `{"accountId":"test","destroy":["`+ids["Junk"]+`"]}`)
	if got := idsIn(res, "destroyed"); len(got) != 1 {
		t.Fatalf("the mailbox was not destroyed: %v", res)
	}

	if res["newState"] != state {
		t.Error("the state moved past a role the response does not tell of")
	}

	res = mailCall(t, s, "Mailbox/changes", `{"accountId":"test","sinceState":"`+state+`"}`)
	if !slices.Contains(idsIn(res, "updated"), ids["Spam"]) {
		t.Errorf("the client is not told of the new holder: %v", res)
	}
}

// TestMailboxSetKeepsTheStateForItsOwnMailboxes: the new holder is a
// mailbox the same call updated. The response names it and not its role.
func TestMailboxSetKeepsTheStateForItsOwnMailboxes(t *testing.T) {
	s, _ := roleFixture(t)
	state, _, ids := roleState(t, s, "junk")

	res := mailCall(t, s, "Mailbox/set", `{"accountId":"test","update":{"`+ids["Spam"]+
		`":{"isSubscribed":true}},"destroy":["`+ids["Junk"]+`"]}`)
	if got := idsIn(res, "destroyed"); len(got) != 1 {
		t.Fatalf("the mailbox was not destroyed: %v", res)
	}

	if res["newState"] != state {
		t.Error("the state moved past a role the response does not tell of")
	}
}

// TestMailboxChangesKeepsToMaxChanges: one entry of the log that changes
// more mailboxes than the client takes is not cut and not exceeded.
func TestMailboxChangesKeepsToMaxChanges(t *testing.T) {
	s, u := roleFixture(t)
	state, _, _ := roleState(t, s, "junk")

	if err := u.RenameMailbox("Unwanted", "Bulk"); err != nil {
		t.Fatal(err)
	}

	args := `{"accountId":"test","sinceState":"` + state + `","maxChanges":`
	if got := mailError(t, s, "Mailbox/changes", args+`2}`); got != errCannotCalculateChanges {
		t.Errorf("maxChanges 2 gave %s, want %s", got, errCannotCalculateChanges)
	}

	if got := idsIn(mailCall(t, s, "Mailbox/changes", args+`3}`), "updated"); len(got) != 3 {
		t.Errorf("maxChanges 3 gave %v, want the three marked mailboxes", got)
	}
}
