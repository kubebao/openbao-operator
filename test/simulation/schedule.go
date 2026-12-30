// Package simulation runs synchronous test callbacks on a virtual clock.
// Callbacks supply all external behavior and read time through Schedule.Now.
package simulation

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
)

var (
	// ErrStalled means the schedule ran out of work before the stop condition held.
	ErrStalled = errors.New("no pending events")
	// ErrLimit means the next event would exceed a run bound.
	ErrLimit = errors.New("simulation limit reached")
)

// Controllers maps independent controller names to one reconciliation each.
// A positive delay requests another call. Zero waits for an explicit trigger.
// Translate expected retryable errors to delays in the binding. Errors stop the run.
type Controllers map[string]func() (time.Duration, error)

const (
	External = "external"
	Trigger  = "trigger"
	Requeue  = "requeue"
)

// Event identifies one callback. ID is the insertion sequence, Cause is the ID
// of the scheduling callback (zero for initial inputs), and Process identifies
// the manager at dispatch. Delayed external work can cross process boundaries.
type Event struct {
	ID, Cause, Process int
	At                 time.Time
	Kind, Name         string
}

type pending struct {
	Event
	work func() error
}

// Schedule runs one callback at a time in order of due time, then insertion.
type Schedule struct {
	now         time.Time
	process     int
	factory     func(*Schedule) Controllers
	controllers Controllers
	nextID      int
	queue       []pending
	current     Event
	trace       []Event
}

// New starts process 1. The factory builds fresh controller state and cache
// views on each start. The scenario owns the world outside the factory.
// Schedule controller triggers after the factory returns.
func New(start time.Time, factory func(*Schedule) Controllers) *Schedule {
	s := &Schedule{now: start.Round(0), factory: factory}
	s.Restart()
	return s
}

// Restart discards pending controller calls. It does not enqueue a startup
// reconcile. If called during a reconcile, the old call must still return.
func (s *Schedule) Restart() {
	s.queue = slices.DeleteFunc(s.queue, func(p pending) bool { return p.Kind != External })
	s.process++
	s.controllers = nil
	s.controllers = s.factory(s)
}

func (s *Schedule) Now() time.Time { return s.now }
func (s *Schedule) Process() int   { return s.process }

// Current returns the event in progress or the zero value between callbacks.
func (s *Schedule) Current() Event { return s.current }

// Trace returns a copy of dispatched events in execution order.
func (s *Schedule) Trace() []Event { return slices.Clone(s.trace) }

// After schedules external work that survives restart. Capture the original
// request and subject identity in work, and revalidate them on delivery.
func (s *Schedule) After(delay time.Duration, name string, work func() error) error {
	if work == nil {
		return fmt.Errorf("missing work for %q", name)
	}
	return s.enqueue(delay, External, name, work)
}

// Trigger schedules one controller call in the current process.
func (s *Schedule) Trigger(delay time.Duration, name string) error {
	if s.controllers[name] == nil {
		return fmt.Errorf("unknown controller %q", name)
	}
	return s.enqueue(delay, Trigger, name, nil)
}

func (s *Schedule) enqueue(delay time.Duration, kind, name string, work func() error) error {
	if delay < 0 {
		return fmt.Errorf("negative delay for %s %q: %s", kind, name, delay)
	}
	// A controller here owns a single request key. Like the client-go
	// delaying queue, keep only the earliest pending timer for that key.
	if kind == Requeue {
		for i, p := range s.queue {
			if p.Kind == kind && p.Name == name {
				if !s.now.Add(delay).Before(p.At) {
					return nil
				}
				s.queue = slices.Delete(s.queue, i, i+1)
				break
			}
		}
	}
	s.nextID++
	event := Event{ID: s.nextID, Cause: s.current.ID, At: s.now.Add(delay), Kind: kind, Name: name}
	// Insert after all ties, including events queued before the current callback.
	i := sort.Search(len(s.queue), func(i int) bool { return s.queue[i].At.After(event.At) })
	s.queue = slices.Insert(s.queue, i, pending{Event: event, work: work})
	return nil
}

// DropRequeue suppresses the earliest pending timer for one controller.
func (s *Schedule) DropRequeue(name string) bool {
	for i, p := range s.queue {
		if p.Kind == Requeue && p.Name == name {
			s.queue = slices.Delete(s.queue, i, i+1)
			return true
		}
	}
	return false
}

// Limits bounds one RunUntil call. Zero permits no use of that resource.
type Limits struct {
	MaxDuration   time.Duration
	MaxEvents     int
	MaxReconciles int
}

// RunUntil checks done before each dispatch. It leaves undispatched events
// queued, including the first event that would exceed a limit.
func (s *Schedule) RunUntil(limits Limits, done func() bool) error {
	if s.current.ID != 0 {
		return errors.New("cannot run the schedule inside a callback")
	}
	deadline := s.now.Add(limits.MaxDuration)
	events, reconciles := 0, 0
	for !done() {
		if len(s.queue) == 0 {
			if len(s.trace) == 0 {
				return ErrStalled
			}
			return fmt.Errorf("%w after %+v", ErrStalled, s.trace[len(s.trace)-1])
		}
		next := s.queue[0]
		next.Process = s.process
		if next.Kind != External {
			reconciles++
		}
		switch {
		case next.At.After(deadline):
			return fmt.Errorf("%w: duration %s before %+v", ErrLimit, limits.MaxDuration, next.Event)
		case events >= limits.MaxEvents:
			return fmt.Errorf("%w: %d events before %+v", ErrLimit, limits.MaxEvents, next.Event)
		case reconciles > limits.MaxReconciles:
			return fmt.Errorf("%w: %d reconciles before %+v", ErrLimit, limits.MaxReconciles, next.Event)
		}
		s.queue[0] = pending{}
		s.queue = s.queue[1:]
		events++
		if err := s.dispatch(next); err != nil {
			return fmt.Errorf("dispatch %s %q (id=%d): %w", next.Kind, next.Name, next.ID, err)
		}
	}
	return nil
}

func (s *Schedule) dispatch(next pending) error {
	s.now, s.current = next.At, next.Event
	s.trace = append(s.trace, next.Event)
	defer func() { s.current = Event{} }()
	if next.Kind == External {
		return next.work()
	}
	delay, err := s.controllers[next.Name]()
	if err != nil || delay == 0 || next.Process != s.process {
		return err
	}
	return s.enqueue(delay, Requeue, next.Name, nil)
}
