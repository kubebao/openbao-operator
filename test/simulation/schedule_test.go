package simulation_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kubebao/openbao-operator/test/simulation"
)

const (
	health    = "health"
	lifecycle = "lifecycle"
)

func TestReplayAcrossRestart(t *testing.T) {
	start := time.Unix(0, 0).UTC()
	delivery := start.Add(3 * time.Second)
	want := []simulation.Event{
		{ID: 1, Process: 1, At: start, Kind: simulation.Trigger, Name: health},
		{ID: 2, Process: 1, At: start, Kind: simulation.Trigger, Name: lifecycle},
		// The old manager loses trigger 3 and timer 4. Work submitted by event 2 survives.
		{ID: 5, Cause: 2, Process: 2, At: delivery, Kind: simulation.External, Name: "deliver"},
		{ID: 6, Cause: 5, Process: 2, At: delivery, Kind: simulation.Trigger, Name: health},
		{ID: 7, Cause: 6, Process: 2, At: delivery.Add(time.Second), Kind: simulation.Requeue, Name: health},
	}
	for range 2 {
		if got := replay(t, start); !slices.Equal(got, want) {
			t.Fatalf("trace = %+v, want %+v", got, want)
		}
	}
}

func replay(t *testing.T, start time.Time) []simulation.Event {
	t.Helper()
	live := []int{3}
	var cache *simulation.View[[]int]
	done := false
	s := simulation.New(start, func(s *simulation.Schedule) simulation.Controllers {
		cache = simulation.NewView(slices.Clone[[]int])
		calls := 0
		return simulation.Controllers{
			health: func() (time.Duration, error) {
				calls++
				if s.Process() == 1 {
					cache.Deliver(live)
				} else if sample, ok := cache.Read(); !ok || sample[0] != 2 {
					t.Fatalf("health received %v, want committed change", sample)
				}
				done = calls == 2
				return time.Second, nil
			},
			lifecycle: func() (time.Duration, error) {
				// The API commits the update immediately before the restart.
				live[0]--
				if old, ok := cache.Read(); !ok || old[0] != 3 {
					t.Fatalf("commit changed cached value to %v", old)
				}
				err := s.After(3*time.Second, "deliver", func() error {
					if _, ok := cache.Read(); ok {
						t.Fatal("new manager inherited an observation")
					}
					cache.Deliver(live)
					return s.Trigger(0, health)
				})
				if err != nil {
					return 0, err
				}
				s.Restart()
				return time.Second, nil // This timer belongs to the old process.
			},
		}
	})
	for _, name := range []string{health, lifecycle} {
		if err := s.Trigger(0, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Trigger(time.Second, lifecycle); err != nil {
		t.Fatal(err)
	}
	limits := simulation.Limits{MaxDuration: 4 * time.Second, MaxEvents: 5, MaxReconciles: 4}
	if err := s.RunUntil(limits, func() bool { return done }); err != nil {
		t.Fatal(err)
	}
	return s.Trace()
}

func TestLostWakeup(t *testing.T) {
	calls := 0
	s := simulation.New(time.Time{}, func(*simulation.Schedule) simulation.Controllers {
		return simulation.Controllers{
			health: func() (time.Duration, error) {
				calls++
				return time.Second, nil
			},
		}
	})
	limits := simulation.Limits{MaxDuration: time.Minute, MaxEvents: 3, MaxReconciles: 2}
	if err := s.Trigger(0, health); err != nil {
		t.Fatal(err)
	}
	if err := s.After(time.Second, "drop", func() error {
		if !s.DropRequeue(health) || s.DropRequeue(health) {
			t.Fatal("expected exactly one pending requeue")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	err := s.RunUntil(limits, func() bool { return calls == 2 })
	if !errors.Is(err, simulation.ErrStalled) || calls != 1 {
		t.Fatalf("got %d calls and %v, want one call and a stall", calls, err)
	}
}

func TestRunBounds(t *testing.T) {
	tests := []struct {
		name   string
		limits simulation.Limits
	}{
		{"duration", simulation.Limits{MaxDuration: time.Second, MaxEvents: 3, MaxReconciles: 3}},
		{"events", simulation.Limits{MaxDuration: time.Minute, MaxEvents: 2, MaxReconciles: 3}},
		{"reconciles", simulation.Limits{MaxDuration: time.Minute, MaxEvents: 3, MaxReconciles: 2}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			start := time.Time{}
			s := simulation.New(start, func(*simulation.Schedule) simulation.Controllers {
				return simulation.Controllers{health: func() (time.Duration, error) { return time.Second, nil }}
			})
			if err := s.Trigger(0, health); err != nil {
				t.Fatal(err)
			}
			err := s.RunUntil(test.limits, func() bool { return false })
			if !errors.Is(err, simulation.ErrLimit) || len(s.Trace()) != 2 || s.Now() != start.Add(time.Second) {
				t.Fatalf("unexpected stop at %v after %+v: %v", s.Now(), s.Trace(), err)
			}
		})
	}
}

func TestExplicitTriggersAndErrors(t *testing.T) {
	failure := errors.New("reconcile failed")
	s := simulation.New(time.Time{}, func(*simulation.Schedule) simulation.Controllers {
		return simulation.Controllers{health: func() (time.Duration, error) { return time.Second, failure }}
	})
	limits := simulation.Limits{MaxEvents: 1, MaxReconciles: 1}
	never := func() bool { return false }
	if s.Trigger(0, lifecycle) == nil || s.Trigger(-time.Second, health) == nil {
		t.Fatal("accepted invalid trigger")
	}
	if err := s.RunUntil(limits, never); !errors.Is(err, simulation.ErrStalled) {
		t.Fatalf("run without a trigger = %v, want stall", err)
	}
	if err := s.Trigger(0, health); err != nil {
		t.Fatal(err)
	}
	if err := s.RunUntil(limits, never); !errors.Is(err, failure) || s.DropRequeue(health) {
		t.Fatalf("run = %v, want callback failure without automatic retry", err)
	}
}

func TestSnapshotIsolation(t *testing.T) {
	cache := simulation.NewView(slices.Clone[[]int])
	stale := []int{1}
	cache.Deliver([]int{2})
	cache.Deliver(stale)
	stale[0]++
	read, _ := cache.Read()
	read[0]++
	if got, ok := cache.Read(); !ok || got[0] != 1 {
		t.Fatalf("cache = %v, want [1]", got)
	}
}

func TestOnePendingTimerPerController(t *testing.T) {
	start := time.Unix(0, 0)
	var timers []time.Duration
	s := simulation.New(start, func(s *simulation.Schedule) simulation.Controllers {
		return simulation.Controllers{health: func() (time.Duration, error) {
			if s.Current().Kind == simulation.Requeue {
				timers = append(timers, s.Now().Sub(start))
				return 0, nil
			}
			if s.Now().Sub(start) == time.Second {
				return 2 * time.Second, nil
			}
			return 10 * time.Second, nil
		}}
	})
	for i := range 3 {
		if err := s.Trigger(time.Duration(i)*time.Second, health); err != nil {
			t.Fatal(err)
		}
	}
	done := false
	if err := s.After(15*time.Second, "end", func() error { done = true; return nil }); err != nil {
		t.Fatal(err)
	}
	bounds := simulation.Limits{MaxDuration: time.Minute, MaxEvents: 10, MaxReconciles: 10}
	if err := s.RunUntil(bounds, func() bool { return done }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(timers, []time.Duration{3 * time.Second}) {
		t.Fatalf("expected earliest timer only, got %v", timers)
	}
}
