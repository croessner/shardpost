package jmap

import (
	"maps"
	"sync"
	"time"
)

// The lookups of addresses that turn out to be no principal of this
// server are an oracle: whoever can log in could ask, request after
// request, which addresses exist. jmap.max_principal_lookups bounds one
// request; missBudget bounds an account across requests. Every account
// has a bucket of misses that refills at jmap.principal_miss_per_minute;
// a lookup is only made while the bucket holds a miss, and only a miss
// takes one out of it. A lookup that finds a principal costs nothing, so
// sharing with the colleagues one knows is never held back.
//
// The buckets live in the memory of one process: each front-end of a
// deployment grants its own rate, and a restart refills them. That is a
// bound on the oracle, not a quota; Nauthilus sees every lookup with the
// client's address and can rate-limit on top.

// defaultPrincipalMissPerMinute is the refill rate a configuration that
// says nothing gets.
const defaultPrincipalMissPerMinute = 30

// maxMissBuckets bounds the accounts the process keeps a bucket for; a
// full bucket is dropped first, the least recently used after that.
const maxMissBuckets = 10000

// missBucket is one account's misses.
type missBucket struct {
	tokens float64
	// last is when tokens was computed, used when the account last
	// missed.
	last, used time.Time
}

// missBudget is the buckets of one process.
type missBudget struct {
	mu      sync.Mutex
	rate    float64 // misses per minute, and the size of a bucket
	buckets map[string]*missBucket
	now     func() time.Time
}

// newMissBudget builds the budget; perMinute <= 0 takes the default.
func newMissBudget(perMinute int) *missBudget {
	if perMinute <= 0 {
		perMinute = defaultPrincipalMissPerMinute
	}

	return &missBudget{rate: float64(perMinute), buckets: map[string]*missBucket{}, now: time.Now}
}

// refill tops a bucket up to now.
func (m *missBudget) refill(b *missBucket, now time.Time) {
	b.tokens = min(m.rate, b.tokens+now.Sub(b.last).Minutes()*m.rate)
	b.last = now
}

// allow reports whether the account may make a lookup that may miss.
func (m *missBudget) allow(account string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	b := m.buckets[account]
	if b == nil {
		return true
	}

	m.refill(b, m.now())

	return b.tokens >= 1
}

// miss takes one miss out of the account's bucket.
func (m *missBudget) miss(account string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()

	b := m.buckets[account]
	if b == nil {
		m.makeRoom(now)

		b = &missBucket{tokens: m.rate, last: now}
		m.buckets[account] = b
	}

	m.refill(b, now)
	b.tokens = max(b.tokens-1, 0)
	b.used = now
}

// The found principals a process remembers, and for how long: until then a
// client can name in a request what it found in an earlier one.
const (
	maxFoundPrincipals = 50000
	foundPrincipalTTL  = time.Hour
)

// foundKey is a principal id as one user found it.
type foundKey struct{ account, id string }

// foundPrincipals are the principals users found by their address, where
// the ids are not the names. An id leads to a name only for the user who
// named it before, so that nobody can turn ids into addresses.
type foundPrincipals struct {
	mu    sync.Mutex
	names map[foundKey]foundName
	now   func() time.Time
}

// foundName is the name an id was found with.
type foundName struct {
	name  string
	until time.Time
}

func newFoundPrincipals() *foundPrincipals {
	return &foundPrincipals{names: map[foundKey]foundName{}, now: time.Now}
}

// add remembers a principal the user of an account found. At the bound the
// expired ones go, and a tenth of all if none is.
func (f *foundPrincipals) add(account string, p *principal) {
	f.mu.Lock()
	defer f.mu.Unlock()

	now := f.now()

	if len(f.names) >= maxFoundPrincipals {
		maps.DeleteFunc(f.names, func(_ foundKey, n foundName) bool { return now.After(n.until) })
	}

	if len(f.names) >= maxFoundPrincipals {
		n := maxFoundPrincipals / 10

		maps.DeleteFunc(f.names, func(foundKey, foundName) bool { n--; return n >= 0 })
	}

	f.names[foundKey{account, p.id}] = foundName{name: p.name, until: now.Add(foundPrincipalTTL)}
}

// name is the name the user of an account found an id with.
func (f *foundPrincipals) name(account, id string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	n, ok := f.names[foundKey{account, id}]
	if !ok || f.now().After(n.until) {
		return "", false
	}

	return n.name, true
}

// makeRoom keeps the map below maxMissBuckets before one more is added:
// the buckets that are full again carry no state and go first, then the
// least recently used.
func (m *missBudget) makeRoom(now time.Time) {
	if len(m.buckets) < maxMissBuckets {
		return
	}

	var (
		oldest    string
		oldestAt  time.Time
		foundFull bool
	)

	for account, b := range m.buckets {
		if b.tokens+now.Sub(b.last).Minutes()*m.rate >= m.rate {
			delete(m.buckets, account)

			foundFull = true

			continue
		}

		if oldest == "" || b.used.Before(oldestAt) {
			oldest, oldestAt = account, b.used
		}
	}

	if !foundFull && oldest != "" {
		delete(m.buckets, oldest)
	}
}
