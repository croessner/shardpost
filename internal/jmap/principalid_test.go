package jmap

import (
	"encoding/json"
	"strings"
	"testing"
)

// The unique user ids of the principal fixture's accounts.
const (
	idAlice = "u-alice"
	idBob   = "u-bob"
	idCarol = "u-carol"
	idErin  = "u-erin"
	idFar   = "u-far"
)

// newPrincipalIDs is the principal fixture of a server whose ids are the
// unique user ids of the directory. dave has none: he is not in it.
func newPrincipalIDs(t *testing.T, customize ...func(*Options)) *principals {
	t.Helper()

	f := newPrincipals(t, append([]func(*Options){func(o *Options) { o.UniqueAccountID = true }}, customize...)...)
	f.dir.uid = map[string]string{pAlice: idAlice, pBob: idBob, pCarol: idCarol, pErin: idErin, pFar: idFar}

	return f
}

// shareOf reads shareWith of a mailbox of alice's.
func (f *principals) shareOf(t *testing.T, name string) map[string]any {
	t.Helper()

	for _, o := range f.ok(t, pAlice, "Mailbox/get", `{"properties":["name","shareWith"]}`)["list"].([]any) {
		if box := o.(map[string]any); box[propName] == name {
			with, _ := box[propShareWith].(map[string]any)

			return with
		}
	}

	t.Fatalf("no mailbox %s", name)

	return nil
}

// TestPrincipalIDsAreAccountIDs: with the unique user id every principal id
// a client sees is the id of the principal's account and a valid Id, and
// the names stay names.
func TestPrincipalIDsAreAccountIDs(t *testing.T) {
	f := newPrincipalIDs(t)

	ses := sessionAs(t, f.s, pAlice)

	var self struct{ CurrentUserPrincipalID string }
	if err := json.Unmarshal(ses.Accounts[idAlice].AccountCapabilities[CapPrincipals], &self); err != nil ||
		self.CurrentUserPrincipalID != idAlice {
		t.Errorf("current user principal %+v, %v", self, err)
	}

	for id := range map[string]bool{idAlice: true, idCarol: true} {
		var owner struct{ AccountIDForPrincipal, PrincipalID string }
		if err := json.Unmarshal(ses.Accounts[id].AccountCapabilities[CapPrincipalsOwner], &owner); err != nil ||
			owner.AccountIDForPrincipal != idAlice || owner.PrincipalID != id {
			t.Errorf("owner of %s: %+v, %v", id, owner, err)
		}
	}
}

// TestPrincipalIDsAndNames: a principal has the id of its account, and the
// account name as its name and email only.
func TestPrincipalIDsAndNames(t *testing.T) {
	f := newPrincipalIDs(t)
	names := map[string]string{}

	for _, o := range f.ok(t, pAlice, "Principal/get", `{"ids":null}`)["list"].([]any) {
		p := o.(map[string]any)
		id := p[propID].(string)
		names[p[propName].(string)] = id

		if !validID(id) || p[propEmail] != p[propName] {
			t.Errorf("principal %v", p)
		}
	}

	if len(names) != 4 || names[pAlice] != idAlice || names[pBob] != idBob || names[pCarol] != idCarol ||
		!strings.HasPrefix(names[pDave], goneAccountID) {
		t.Errorf("principals %v", names)
	}

	// The account name is no id any more.
	if got := resultIDs(f.ok(t, pAlice, "Principal/get", `{"ids":["`+pBob+`"]}`)); len(got) != 0 {
		t.Errorf("found by the name: %v", got)
	}
}

// TestPrincipalIDFound: a person that shares nothing with the user is found
// by the exact address, and then by the id, on another front-end too if the
// directory finds accounts by it.
func TestPrincipalIDFound(t *testing.T) {
	f := newPrincipalIDs(t)
	get := `{"ids":["` + idErin + `"]}`

	if got := resultIDs(f.ok(t, pAlice, "Principal/get", get)); len(got) != 0 {
		t.Errorf("an id nobody was found by: %v", got)
	}

	if got := resultIDs(f.ok(t, pAlice, "Principal/query", `{"filter":{"email":"`+pErin+`"}}`)); len(got) != 1 || got[0] != idErin {
		t.Errorf("found by address: %v", got)
	}

	if got := resultIDs(f.ok(t, pAlice, "Principal/get", get)); len(got) != 1 || got[0] != idErin {
		t.Errorf("found by id: %v", got)
	}

	for _, address := range []string{pFar, pAlias, pNone} {
		if got := resultIDs(f.ok(t, pAlice, "Principal/query", `{"filter":{"email":"`+address+`"}}`)); len(got) != 0 {
			t.Errorf("%s is %v", address, got)
		}
	}

	other := newPrincipalIDs(t)
	other.dir.byUID = true

	if got := resultIDs(other.ok(t, pAlice, "Principal/get", `{"ids":["`+idErin+`","`+idFar+`"]}`)); len(got) != 1 || got[0] != idErin {
		t.Errorf("found by id in the directory: %v", got)
	}
}

// TestPrincipalIDMoved: an id that went to another account does not lead to
// the one that had it.
func TestPrincipalIDMoved(t *testing.T) {
	f := newPrincipalIDs(t)

	f.ok(t, pAlice, "Principal/query", `{"filter":{"email":"`+pErin+`"}}`)
	f.dir.uid[pErin] = "u-erin-2"

	res := f.setTeam(t, pAlice, idAlice, `{"shareWith/`+idErin+`":{"mayReadItems":true}}`)
	if res["notUpdated"].(map[string]any)[f.team] == nil {
		t.Errorf("shared with an id nobody has: %v", res)
	}

	if acl := aclOf(t, f.alice, "Team"); len(acl) != 1 {
		t.Errorf("the ACL is %v", acl)
	}
}

// TestShareWithIDs: shareWith is keyed by ids, and the ACL by names.
func TestShareWithIDs(t *testing.T) {
	for _, c := range []struct {
		name, patch string
		want        map[string]string
	}{
		{"one right", `{"shareWith/u-bob/maySetKeywords":true}`, map[string]string{pBob: "lrswp"}},
		{"whole map", `{"shareWith":{"u-erin":{"mayReadItems":true}}}`, map[string]string{pErin: "lr"}},
		{"whole map as shown", `{"shareWith":{"u-bob":{"mayReadItems":true,"maySetSeen":true},"u-erin":{"mayReadItems":true}}}`,
			map[string]string{pBob: "lrsp", pErin: "lr"}},
		{"remove", `{"shareWith/u-bob":null}`, map[string]string{}},
		{"null", `{"shareWith":null}`, map[string]string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPrincipalIDs(t)
			f.ok(t, pAlice, "Principal/query", `{"filter":{"email":"`+pErin+`"}}`)

			res := f.setTeam(t, pAlice, idAlice, c.patch)
			if res["notUpdated"].(map[string]any)[f.team] != nil {
				t.Fatalf("not updated: %v", res["notUpdated"])
			}

			acl := aclOf(t, f.alice, "Team")
			if len(acl) != len(c.want) {
				t.Errorf("the ACL is %v", acl)
			}

			for name, want := range c.want {
				if acl[name] != want {
					t.Errorf("%s holds %q, want %q", name, acl[name], want)
				}
			}

			with := f.shareOf(t, "Team")
			if len(with) != len(c.want) {
				t.Errorf("shareWith is %v", with)
			}

			for name := range c.want {
				if with[f.dir.uid[name]] == nil {
					t.Errorf("shareWith misses %s: %v", name, with)
				}
			}
		})
	}
}

// TestShareWithIDsRefused: names, the owner and unknown ids are refused.
func TestShareWithIDsRefused(t *testing.T) {
	f := newPrincipalIDs(t)

	for _, id := range []string{pBob, pErin, idAlice, idErin, idFar, publicAccountID, "_gone-0011", "anyone"} {
		res := f.setTeam(t, pAlice, idAlice, `{"shareWith/`+id+`":{"mayReadItems":true}}`)

		serr, _ := res["notUpdated"].(map[string]any)[f.team].(map[string]any)
		if serr["type"] != setInvalidProperties {
			t.Errorf("%s: %v", id, res)
		}
	}

	if acl := aclOf(t, f.alice, "Team"); len(acl) != 1 || acl[pBob] != "lrsp" {
		t.Errorf("the ACL is %v", acl)
	}
}

// TestShareWithGoneAccount: an entry of an account that is gone has an id
// of its own, by which a client can keep it or take it out.
func TestShareWithGoneAccount(t *testing.T) {
	f := newPrincipalIDs(t)
	with := f.shareOf(t, "Solo")

	if len(with) != 1 {
		t.Fatalf("Solo is shared with %v", with)
	}

	boxes := f.ok(t, pAlice, "Mailbox/query", `{"filter":{"name":"Solo"}}`)
	solo := resultIDs(boxes)[0]

	for id := range with {
		if !strings.HasPrefix(id, goneAccountID) || !validID(id) {
			t.Fatalf("the entry of dave is %q", id)
		}

		// It is no way to give him rights elsewhere.
		res := f.setTeam(t, pAlice, idAlice, `{"shareWith/`+id+`":{"mayReadItems":true}}`)
		if res["notUpdated"].(map[string]any)[f.team] == nil {
			t.Errorf("shared with an account that is gone: %v", res)
		}

		f.ok(t, pAlice, "Mailbox/set", `{"accountId":"`+idAlice+`","update":{"`+solo+`":{"shareWith/`+id+`":null}}}`)
	}

	acl := aclOf(t, f.alice, "Solo")
	if _, ok := acl[pDave]; ok || acl["anyone"] != "l" || acl["-"+pBob] != "r" {
		t.Errorf("the ACL is %v", acl)
	}
}

// TestShareWithIDsDown: while an id cannot be read, shareWith is an error
// and not a map without that principal, and nothing is written.
func TestShareWithIDsDown(t *testing.T) {
	f := newPrincipalIDs(t)
	f.dir.down = true

	for _, c := range []struct{ method, args string }{
		{"Mailbox/get", `{"properties":["shareWith"]}`},
		{"Principal/get", `{"ids":null}`},
		{"Principal/query", `{}`},
	} {
		if name, res := f.call(t, pAlice, c.method, c.args); name != "error" || res["type"] != errServerUnavailable {
			t.Errorf("%s: %s %v", c.method, name, res)
		}
	}

	if name, res := f.call(t, pAlice, "Mailbox/get", `{"properties":["name"]}`); name != "Mailbox/get" {
		t.Errorf("without shareWith: %s %v", name, res)
	}

	res := f.setTeam(t, pAlice, idAlice, `{"shareWith":null}`)
	if serr, _ := res["notUpdated"].(map[string]any)[f.team].(map[string]any); serr["type"] != setServerFail {
		t.Errorf("written without the ids: %v", res)
	}

	if acl := aclOf(t, f.alice, "Team"); acl[pBob] != "lrsp" {
		t.Errorf("the ACL is %v", acl)
	}
}

// TestShareNotificationIDs: changedBy names the principal by its id, and
// one that is gone as no principal.
func TestShareNotificationIDs(t *testing.T) {
	f := newPrincipalIDs(t)
	f.ok(t, pAlice, "Principal/query", `{"filter":{"email":"`+pErin+`"}}`)
	f.setTeam(t, pAlice, idAlice, `{"shareWith/`+idErin+`":{"mayReadItems":true}}`)

	list := f.notices(t, pErin)
	if len(list) != 1 {
		t.Fatalf("erin has %d notifications", len(list))
	}

	by, _ := list[0][propChangedBy].(map[string]any)
	if by[propPrincipalID] != idAlice || by[propName] != pAlice || by[propEmail] != pAlice {
		t.Errorf("changedBy %v", by)
	}

	sess := &session{account: pErin, id: idErin, srv: f.s, log: f.s.o.Log}

	by, err := changedBy(sess, pDave)
	if err != nil || by[propPrincipalID] != nil || by[propName] != pDave {
		t.Errorf("changedBy of an account that is gone: %v, %v", by, err)
	}
}
