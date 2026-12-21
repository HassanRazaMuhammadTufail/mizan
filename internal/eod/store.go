package eod

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// State is a step's state in the run log.
type State string

// Step states.
const (
	Pending State = "pending"
	Running State = "running" // started; on restart treated as pending
	Done    State = "done"
	Failed  State = "failed"
)

// StepRecord is one (business date, step) row of the run log.
type StepRecord struct {
	Step      string
	State     State
	Attempts  int
	StartedAt time.Time // zero if never started
	EndedAt   time.Time // zero unless done or failed
	Error     string    // last error, also while still retrying
	Permanent bool      // failed and needs an operator
	Outcome   string    // what the step did, for the report
	Manual    bool      // marked done by an operator
}

// AuditEntry is one operator override, as the store recorded it.
type AuditEntry struct {
	Action  string // "eod_step.mark_done" or "eod_step.rerun"
	Subject string // "<date>/<step>"
	Actor   string
	Reason  string
	From    State // the state before
}

// Audit actions.
const (
	ActionMarkDone = "eod_step.mark_done"
	ActionRerun    = "eod_step.rerun"
)

// Store is the run log. Every write the orchestrator makes names its lease
// owner, and the store refuses it (ErrLeaseLost) unless that owner holds an
// unexpired lease on the date: a stalled orchestrator that lost its lease
// cannot overwrite what its successor recorded.
type Store interface {
	// Acquire takes the lease on date for owner, or renews it if owner holds
	// it, until ttl from now, creating the date's run and any missing step
	// rows (pending). It reports false if another owner's lease is live.
	Acquire(ctx context.Context, date time.Time, owner string, steps []string, ttl time.Duration) (bool, error)
	// Release gives the lease up, and records the run complete if every step
	// is done.
	Release(ctx context.Context, date time.Time, owner string) error
	// Steps returns the date's step rows, sorted by name.
	Steps(ctx context.Context, date time.Time) ([]StepRecord, error)

	// Begin records a new attempt: running, attempts+1, started now.
	Begin(ctx context.Context, date time.Time, owner, step string) (attempt int, err error)
	// Retrying records the last error of an attempt that will be retried.
	Retrying(ctx context.Context, date time.Time, owner, step, msg string) error
	// Finish records the step done with its outcome.
	Finish(ctx context.Context, date time.Time, owner, step, outcome string) error
	// Fail records the step failed.
	Fail(ctx context.Context, date time.Time, owner, step, msg string, permanent bool) error

	// MarkDone is the operator override: the step is done without running,
	// with reason, recorded in the audit log in the same transaction.
	// ErrRunInProgress while a lease is live.
	MarkDone(ctx context.Context, date time.Time, step, actor, reason string) error
	// Rerun is the operator override that sets a step back to pending
	// (attempts kept), audited the same way. Dependents already done are
	// left done; rerun them too if they must see the new result.
	Rerun(ctx context.Context, date time.Time, step, actor, reason string) error
}

var (
	actorRE = regexp.MustCompile(`^user:[A-Za-z0-9_.-]{1,64}$`)
	ownerRE = regexp.MustCompile(`^[A-Za-z0-9_.:@-]{1,128}$`)
)

// checkOverride validates an operator request: a staff actor and a reason.
func checkOverride(actor, reason string) error {
	if !actorRE.MatchString(actor) {
		return fmt.Errorf("%w: actor %q, want user:<staff id>", ErrBadRequest, actor)
	}
	if r := strings.TrimSpace(reason); len(r) < 5 || len(r) > 500 {
		return fmt.Errorf("%w: a reason of 5 to 500 characters is required", ErrBadRequest)
	}
	return nil
}

func subject(date time.Time, step string) string { return DateString(date) + "/" + step }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// MemStore is an in-memory Store with the same rules as the Postgres one,
// for tests and for a dry run. Its clock is Now (default time.Now).
type MemStore struct {
	Now func() time.Time

	mu    sync.Mutex
	runs  map[string]*memRun
	audit []AuditEntry
}

type memRun struct {
	owner     string
	until     time.Time
	completed bool
	steps     map[string]*StepRecord
}

// NewMemStore returns an empty MemStore.
func NewMemStore() *MemStore { return &MemStore{runs: map[string]*memRun{}} }

func (m *MemStore) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Acquire implements Store.
func (m *MemStore) Acquire(_ context.Context, date time.Time, owner string, steps []string, ttl time.Duration) (bool, error) {
	if !ownerRE.MatchString(owner) {
		return false, fmt.Errorf("%w: owner %q", ErrBadRequest, owner)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := DateString(date)
	r := m.runs[k]
	if r == nil {
		r = &memRun{steps: map[string]*StepRecord{}}
		m.runs[k] = r
	}
	now := m.now()
	if r.owner != "" && r.owner != owner && now.Before(r.until) {
		return false, nil
	}
	r.owner, r.until = owner, now.Add(ttl)
	for _, s := range steps {
		if r.steps[s] == nil {
			r.steps[s] = &StepRecord{Step: s, State: Pending}
		}
	}
	return true, nil
}

// Release implements Store.
func (m *MemStore) Release(_ context.Context, date time.Time, owner string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.runs[DateString(date)]
	if r == nil || r.owner != owner {
		return nil
	}
	r.owner, r.until = "", time.Time{}
	all := true
	for _, s := range r.steps {
		all = all && s.State == Done
	}
	r.completed = all
	return nil
}

// Steps implements Store.
func (m *MemStore) Steps(_ context.Context, date time.Time) ([]StepRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.runs[DateString(date)]
	if r == nil {
		return nil, nil
	}
	out := make([]StepRecord, 0, len(r.steps))
	for _, s := range r.steps {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Step < out[j].Step })
	return out, nil
}

// leased returns the step if owner holds a live lease on date.
func (m *MemStore) leased(date time.Time, owner, step string) (*StepRecord, error) {
	r := m.runs[DateString(date)]
	if r == nil || r.owner != owner || !m.now().Before(r.until) {
		return nil, ErrLeaseLost
	}
	s := r.steps[step]
	if s == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknownStep, step)
	}
	return s, nil
}

// Begin implements Store.
func (m *MemStore) Begin(_ context.Context, date time.Time, owner, step string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.leased(date, owner, step)
	if err != nil {
		return 0, err
	}
	s.State, s.Attempts, s.StartedAt, s.EndedAt, s.Permanent = Running, s.Attempts+1, m.now(), time.Time{}, false
	return s.Attempts, nil
}

// Retrying implements Store.
func (m *MemStore) Retrying(_ context.Context, date time.Time, owner, step, msg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.leased(date, owner, step)
	if err != nil {
		return err
	}
	s.Error = truncate(msg, 2000)
	return nil
}

// Finish implements Store.
func (m *MemStore) Finish(_ context.Context, date time.Time, owner, step, outcome string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.leased(date, owner, step)
	if err != nil {
		return err
	}
	s.State, s.EndedAt, s.Error, s.Permanent, s.Outcome, s.Manual = Done, m.now(), "", false, truncate(outcome, 8000), false
	return nil
}

// Fail implements Store.
func (m *MemStore) Fail(_ context.Context, date time.Time, owner, step, msg string, permanent bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.leased(date, owner, step)
	if err != nil {
		return err
	}
	s.State, s.EndedAt, s.Error, s.Permanent = Failed, m.now(), truncate(msg, 2000), permanent
	return nil
}

func (m *MemStore) override(date time.Time, step, actor, reason, action string, apply func(*StepRecord)) error {
	if err := checkOverride(actor, reason); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.runs[DateString(date)]
	if r == nil || r.steps[step] == nil {
		return fmt.Errorf("%w: %s", ErrUnknownStep, subject(date, step))
	}
	if r.owner != "" && m.now().Before(r.until) {
		return ErrRunInProgress
	}
	s := r.steps[step]
	m.audit = append(m.audit, AuditEntry{Action: action, Subject: subject(date, step), Actor: actor, Reason: strings.TrimSpace(reason), From: s.State})
	apply(s)
	return nil
}

// MarkDone implements Store.
func (m *MemStore) MarkDone(_ context.Context, date time.Time, step, actor, reason string) error {
	return m.override(date, step, actor, reason, ActionMarkDone, func(s *StepRecord) {
		s.State, s.EndedAt, s.Permanent, s.Manual = Done, m.now(), false, true
		s.Outcome = "marked done by " + actor + ": " + strings.TrimSpace(reason)
	})
}

// Rerun implements Store.
func (m *MemStore) Rerun(_ context.Context, date time.Time, step, actor, reason string) error {
	return m.override(date, step, actor, reason, ActionRerun, func(s *StepRecord) {
		s.State, s.EndedAt, s.Permanent, s.Manual, s.Error, s.Outcome = Pending, time.Time{}, false, false, "", ""
	})
}

// Audit returns the overrides recorded so far.
func (m *MemStore) Audit() []AuditEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]AuditEntry(nil), m.audit...)
}

// Expire ends any lease on date now, as if its holder had died.
func (m *MemStore) Expire(date time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.runs[DateString(date)]; r != nil {
		r.until = m.now().Add(-time.Nanosecond)
	}
}

// Completed reports whether the date's run was released with every step done.
func (m *MemStore) Completed(date time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.runs[DateString(date)]
	return r != nil && r.completed
}
