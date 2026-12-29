package calmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"shardpost/internal/metrics"
	"shardpost/internal/model"
)

// Defaults and bounds of the options.
const (
	DefaultMaxBytes = 1 << 20
	DefaultRetryFor = 72 * time.Hour

	poll        = 30 * time.Second
	leaseTTL    = 3 * time.Minute
	page        = 100
	concurrency = 4
	firstRetry  = 30 * time.Second
	maxRetry    = time.Hour
)

// Results (label "result" of imapceph_calendar_messages_total).
const (
	resultQueued  = "queued"
	resultRetried = "retried"
	resultRefused = "refused"
	resultGivenUp = "given_up"
	resultTooBig  = "too_large"
	resultError   = "error"
	resultOther   = "other"
)

// Deliverer hands a message to the calendar server (Client).
type Deliverer interface {
	Deliver(ctx context.Context, m *Message) (Outcome, error)
}

// Options configure a Service.
type Options struct {
	// KV keeps the records and the queue; its index mode must not be off.
	KV model.IndexedKV
	// Server takes the messages (the worker only).
	Server Deliverer
	// Authserv is the server whose Authentication-Results are believed.
	Authserv string
	// MaxBytes bounds a calendar part, RetryFor how long a message is
	// tried; 0 takes the defaults.
	MaxBytes int
	RetryFor time.Duration
	Log      *slog.Logger
	// Now is the clock (time.Now when nil).
	Now func() time.Time
}

// Service queues calendar messages and hands them in.
type Service struct {
	o Options
	q model.DueQueue
}

// New returns the service over the admin store.
func New(o Options) (*Service, error) {
	if o.KV == nil || o.KV.IndexMode() == model.KVIndexOff {
		return nil, errors.New("handing calendar messages over needs the admin store indexes (admin.kv_index write or read)")
	}

	q, err := o.KV.Queue(model.CalendarQueue)
	if err != nil {
		return nil, err
	}

	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}

	if o.RetryFor <= 0 {
		o.RetryFor = DefaultRetryFor
	}

	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}

	if o.Now == nil {
		o.Now = time.Now
	}

	return &Service{o: o, q: q}, nil
}

const recordPrefix = "calendar/msg/"

// record is a waiting message with the place of its entry in the queue.
// The place in the record counts: an entry elsewhere is a leftover of a
// worker that stopped, or lost its lease, between its two writes.
type record struct {
	Message

	Due time.Time `json:"due"`
	Gen uint64    `json:"attempts,omitempty"`
}

func (r *record) key() model.DueKey { return model.DueKey{Due: r.Due, Gen: r.Gen} }

// recordKey is the admin store key of the record of a queue id.
func recordKey(eid string) string {
	owner, _ := ownerOf(eid)

	return recordPrefix + url.PathEscape(owner) + eid[len(owner):]
}

func count(result string) { metrics.CalendarMessages.WithLabelValues(result).Inc() }

// Delivered queues the calendar part of a message that was stored for
// account, if it has one. It never fails the delivery: an error is
// logged, and the message is in the mailbox.
//
// wanted is asked only for a message with such a part.
func (s *Service) Delivered(account string, raw []byte, wanted func() bool) {
	m := Extract(raw, s.o.Authserv)
	if m == nil || !wanted() {
		return
	}

	if len(m.Calendar) > s.o.MaxBytes {
		count(resultTooBig)
		s.o.Log.Warn("calendar: the calendar part is too large to hand over", "account", account, "bytes", len(m.Calendar))

		return
	}

	m.Account, m.Received = account, s.o.Now().UTC()

	if err := s.put(m); err != nil {
		count(resultError)
		s.o.Log.Error("calendar: message not queued for the calendar server", "account", account, "err", err)

		return
	}

	count(resultQueued)
	s.q.Notify()
}

// put writes the entry and then the record, so that no record is ever
// without an entry.
func (s *Service) put(m *Message) error {
	r := record{Message: *m, Due: m.Received}

	raw, err := json.Marshal(&r)
	if err != nil {
		return err
	}

	eid := m.Account + "/" + model.NewGUID()

	if err := s.q.Move(eid, nil, new(r.key())); err != nil {
		return fmt.Errorf("queue: %w", err)
	}

	return s.o.KV.Update(recordKey(eid), func([]byte) ([]byte, error) { return raw, nil })
}

// PurgeAccount removes what waits for an account.
func (s *Service) PurgeAccount(account string) (int, error) {
	n := 0
	far := s.o.Now().Add(100 * 365 * 24 * time.Hour)

	for after := ""; ; {
		entries, err := s.q.DueAfter(far, after, page)
		if err != nil {
			return n, err
		}

		for _, e := range entries {
			if owner, ok := ownerOf(e.ID); !ok || owner != account {
				continue
			}

			if err := s.remove(e); err != nil {
				return n, err
			}

			n++
		}

		if len(entries) < page {
			return n, nil
		}

		after = entries[len(entries)-1].Key()
	}
}

// ownerOf is the account of a queue id.
func ownerOf(eid string) (string, bool) {
	i := strings.LastIndexByte(eid, '/')
	if i <= 0 {
		return "", false
	}

	return eid[:i], true
}

// remove ends a message: the record goes first.
func (s *Service) remove(e model.DueEntry) error {
	if err := s.o.KV.Update(recordKey(e.ID), func([]byte) ([]byte, error) { return nil, nil }); err != nil {
		return err
	}

	return s.q.Move(e.ID, []model.DueKey{e.DueKey}, nil)
}

// Run is the worker. It runs until ctx ends; of all the servers that run
// one, the holder of the lease works.
func (s *Service) Run(ctx context.Context) {
	var lease model.Lease

	defer func() {
		if lease != nil {
			lease.Release()
		}
	}()

	watch := s.watch()

	defer func() {
		if watch != nil {
			watch.Close()
		}
	}()

	for {
		lease = s.keep(lease)

		wait := poll
		if lease != nil {
			wait = s.round(ctx, lease.Lost)
		}

		var (
			events <-chan struct{}
			broken <-chan error
		)

		if watch != nil {
			events, broken = watch.Events(), watch.Errors()
		}

		select {
		case <-ctx.Done():
			return
		case <-events:
		case <-broken:
			// Set up again after the poll; until then it polls.
			watch.Close()

			watch = nil
		case <-time.After(wait):
			if watch == nil {
				watch = s.watch()
			}
		}
	}
}

// watch follows the queue, or returns nil when that does not work.
func (s *Service) watch() model.Watch {
	w, err := s.q.Watch()
	if err != nil {
		s.o.Log.Warn("calendar: watch the queue; polling only", "err", err)
		return nil
	}

	return w
}

// keep returns the lease if it is still held, else a new one or nil.
func (s *Service) keep(lease model.Lease) model.Lease {
	if lease != nil {
		if !lease.Lost() {
			return lease
		}

		lease.Release()
	}

	return s.take()
}

func (s *Service) take() model.Lease {
	l, err := s.o.KV.LockQueue(model.CalendarQueue, leaseTTL)
	if err != nil {
		if !errors.Is(err, model.ErrLocked) {
			s.o.Log.Warn("calendar: worker lease", "err", err)
		}

		return nil
	}

	return l
}

// round hands in what is due and returns how long to wait.
func (s *Service) round(ctx context.Context, lost func() bool) time.Duration {
	now := s.o.Now()

	for after := ""; ; {
		due, err := s.q.DueAfter(now, after, page)
		if err != nil {
			s.o.Log.Warn("calendar: read the queue", "err", err)
			return poll
		}

		s.handleAll(ctx, due, lost)

		if len(due) < page || ctx.Err() != nil || lost() {
			break
		}

		after = due[len(due)-1].Key()
	}

	// The next one; those that are due and still there wait for the poll.
	next, err := s.q.DueAfter(now.Add(poll), model.FormatDueKey("~", model.DueKey{Due: now}), 1)
	if err != nil || len(next) == 0 {
		return poll
	}

	return min(max(next[0].Due.Sub(s.o.Now()), 10*time.Millisecond), poll)
}

func (s *Service) handleAll(ctx context.Context, due []model.DueEntry, lost func() bool) {
	sem := make(chan struct{}, concurrency)

	var wg sync.WaitGroup

	for _, e := range due {
		sem <- struct{}{}

		if ctx.Err() != nil || lost() {
			break
		}

		wg.Go(func() {
			defer func() { <-sem }()

			s.handle(ctx, e)
		})
	}

	wg.Wait()
}

// handle makes one attempt.
func (s *Service) handle(ctx context.Context, e model.DueEntry) {
	log := s.o.Log.With("entry", e.ID)

	raw, err := s.o.KV.Get(recordKey(e.ID))
	if errors.Is(err, model.ErrNotFound) {
		// Its writer may still be between entry and record.
		if s.o.Now().Sub(e.Due) >= model.DueQueueGrace {
			s.done(e, log)
		}

		return
	}

	if err != nil {
		log.Warn("calendar: read a message", "err", err)
		return
	}

	var m record
	if err := json.Unmarshal(raw, &m); err != nil {
		log.Error("calendar: a queued message cannot be read and is dropped", "err", err)
		count(resultError)
		s.done(e, log)

		return
	}

	if !model.SameDueKey(m.key(), e.DueKey) {
		s.move(e, m.key(), log)
		return
	}

	out, err := s.o.Server.Deliver(ctx, &m.Message)

	var refused *RefusedError

	switch {
	case err == nil:
		count(resultLabel(out.Result))
		log.Info("calendar: message handed over", "message_id", m.MessageID, "result", out.Result, "reason", out.Reason)
		s.done(e, log)
	case ctx.Err() != nil: // the server stops; the entry stays as it is
	case errors.As(err, &refused):
		count(resultRefused)
		log.Warn("calendar: message refused", "message_id", m.MessageID, "err", err)
		s.done(e, log)
	case s.o.Now().Sub(m.Received) >= s.o.RetryFor:
		count(resultGivenUp)
		log.Error("calendar: message given up", "message_id", m.MessageID, "attempts", e.Gen+1, "err", err)
		s.done(e, log)
	default:
		count(resultRetried)

		next := model.DueKey{Due: s.o.Now().Add(backoff(e.Gen)), Gen: e.Gen + 1}
		log.Warn("calendar: message not handed over", "message_id", m.MessageID, "next", next.Due, "err", err)

		if err := s.postpone(e, next); err != nil {
			log.Warn("calendar: reschedule", "err", err)
		}
	}
}

// postpone writes the time of the next attempt into the record and then
// moves the entry there. Only the first of two workers that made the same
// attempt sets it; the other one's entry goes to the same place.
func (s *Service) postpone(e model.DueEntry, next model.DueKey) error {
	there := false

	err := s.o.KV.Update(recordKey(e.ID), func(cur []byte) ([]byte, error) {
		if there = cur != nil; !there {
			return nil, nil
		}

		var r record
		if err := json.Unmarshal(cur, &r); err != nil {
			return nil, err
		}

		if !model.SameDueKey(r.key(), e.DueKey) {
			next = r.key()
			return cur, nil
		}

		r.Due, r.Gen = next.Due, next.Gen

		return json.Marshal(&r)
	})
	if err != nil {
		return err
	}

	if !there {
		return s.q.Move(e.ID, []model.DueKey{e.DueKey}, nil)
	}

	return s.q.Move(e.ID, []model.DueKey{e.DueKey}, &next)
}

// move puts an entry where its record says.
func (s *Service) move(e model.DueEntry, to model.DueKey, log *slog.Logger) {
	if err := s.q.Move(e.ID, []model.DueKey{e.DueKey}, &to); err != nil {
		log.Warn("calendar: reschedule", "err", err)
	}
}

func (s *Service) done(e model.DueEntry, log *slog.Logger) {
	if err := s.remove(e); err != nil {
		log.Warn("calendar: remove a finished message", "err", err)
	}
}

// resultLabel keeps the label values to the ones the calendar server is
// known to answer.
func resultLabel(result string) string {
	switch result {
	case "entered", "updated", "ignored":
		return result
	}

	return resultOther
}

// backoff is the time to the next attempt after n+1 failed ones.
func backoff(n uint64) time.Duration {
	d := firstRetry
	for ; n > 0 && d < maxRetry; n-- {
		d *= 2
	}

	return min(d, maxRetry)
}
