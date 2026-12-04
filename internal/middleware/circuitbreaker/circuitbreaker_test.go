package circuitbreaker

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jesus-mata/tanugate/internal/config"
)

func defaultCfg() *config.CircuitBreakerConfig {
	return &config.CircuitBreakerConfig{
		FailureThreshold: 3,
		SuccessThreshold: 2,
		Timeout:          5 * time.Second,
	}
}

func newTestCB(cfg *config.CircuitBreakerConfig, clock *time.Time, opts ...Option) *CircuitBreaker {
	allOpts := []Option{WithClock(func() time.Time { return *clock })}
	allOpts = append(allOpts, opts...)
	return New(cfg, "test-route", allOpts...)
}

func TestClosed_RequestsPassThrough(t *testing.T) {
	now := time.Now()
	cb := newTestCB(defaultCfg(), &now)

	called := false
	err := cb.Execute(func() error {
		called = true
		return nil
	})
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !called {
		t.Fatal("expected fn to be called")
	}
	if cb.State() != StateClosed {
		t.Fatalf("expected StateClosed, got %v", cb.State())
	}
}

func TestClosed_ToOpen_AfterNFailures(t *testing.T) {
	now := time.Now()
	cb := newTestCB(defaultCfg(), &now)

	fail := errors.New("fail")
	for i := 0; i < 3; i++ {
		_ = cb.Execute(func() error { return fail })
	}

	if cb.State() != StateOpen {
		t.Fatalf("expected StateOpen after %d failures, got %v", 3, cb.State())
	}
}

func TestOpen_ImmediateReject(t *testing.T) {
	now := time.Now()
	cb := newTestCB(defaultCfg(), &now)

	fail := errors.New("fail")
	for i := 0; i < 3; i++ {
		_ = cb.Execute(func() error { return fail })
	}

	called := false
	err := cb.Execute(func() error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen, got %v", err)
	}
	if called {
		t.Fatal("fn should not be called when circuit is open")
	}
}

func TestOpen_ToHalfOpen_AfterTimeout(t *testing.T) {
	now := time.Now()
	cb := newTestCB(defaultCfg(), &now)

	fail := errors.New("fail")
	for i := 0; i < 3; i++ {
		_ = cb.Execute(func() error { return fail })
	}

	now = now.Add(6 * time.Second)

	called := false
	_ = cb.Execute(func() error {
		called = true
		return nil
	})

	if !called {
		t.Fatal("expected fn to be called in half-open state")
	}
}

func TestHalfOpen_ToClosed_AfterNSuccesses(t *testing.T) {
	now := time.Now()
	cb := newTestCB(defaultCfg(), &now)

	fail := errors.New("fail")
	for i := 0; i < 3; i++ {
		_ = cb.Execute(func() error { return fail })
	}

	now = now.Add(6 * time.Second)

	// successThreshold = 2
	for i := 0; i < 2; i++ {
		_ = cb.Execute(func() error { return nil })
	}

	if cb.State() != StateClosed {
		t.Fatalf("expected StateClosed, got %v", cb.State())
	}
}

func TestHalfOpen_ToOpen_OnFailure(t *testing.T) {
	now := time.Now()
	cb := newTestCB(defaultCfg(), &now)

	fail := errors.New("fail")
	for i := 0; i < 3; i++ {
		_ = cb.Execute(func() error { return fail })
	}

	now = now.Add(6 * time.Second)

	// One success in half-open, then fail
	_ = cb.Execute(func() error { return nil })
	_ = cb.Execute(func() error { return fail })

	if cb.State() != StateOpen {
		t.Fatalf("expected StateOpen after failure in half-open, got %v", cb.State())
	}
}

func TestConcurrentAccess(t *testing.T) {
	now := time.Now()
	var mu sync.Mutex
	cb := New(defaultCfg(), "test-route",
		WithClock(func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}),
	)

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_ = cb.Execute(func() error {
				if n%3 == 0 {
					return errors.New("fail")
				}
				return nil
			})
		}(i)
	}
	wg.Wait()

	// No panic, no race — test succeeds
	s := cb.State()
	if s != StateClosed && s != StateOpen && s != StateHalfOpen {
		t.Fatalf("unexpected state %v", s)
	}
}

func TestOnStateChangeCallback(t *testing.T) {
	now := time.Now()

	type transition struct {
		route string
		from  State
		to    State
	}
	var transitions []transition

	cb := newTestCB(defaultCfg(), &now, WithOnStateChange(func(route string, from, to State) {
		transitions = append(transitions, transition{route, from, to})
	}))

	fail := errors.New("fail")
	for i := 0; i < 3; i++ {
		_ = cb.Execute(func() error { return fail })
	}

	if len(transitions) != 1 {
		t.Fatalf("expected 1 transition, got %d", len(transitions))
	}
	if transitions[0].from != StateClosed || transitions[0].to != StateOpen {
		t.Fatalf("expected Closed→Open, got %v→%v", transitions[0].from, transitions[0].to)
	}
	if transitions[0].route != "test-route" {
		t.Fatalf("expected route 'test-route', got %q", transitions[0].route)
	}
}

func TestStateString(t *testing.T) {
	tests := []struct {
		state State
		want  string
	}{
		{StateClosed, "closed"},
		{StateOpen, "open"},
		{StateHalfOpen, "half_open"},
		{State(99), "unknown(99)"},
	}
	for _, tt := range tests {
		if got := tt.state.String(); got != tt.want {
			t.Errorf("State(%d).String() = %q, want %q", int(tt.state), got, tt.want)
		}
	}
}

func TestCountersResetOnSuccess(t *testing.T) {
	now := time.Now()
	cb := newTestCB(defaultCfg(), &now)

	fail := errors.New("fail")
	// 2 failures (below threshold of 3)
	_ = cb.Execute(func() error { return fail })
	_ = cb.Execute(func() error { return fail })
	// success resets failure count
	_ = cb.Execute(func() error { return nil })
	// 2 more failures — still below threshold if reset worked
	_ = cb.Execute(func() error { return fail })
	_ = cb.Execute(func() error { return fail })

	if cb.State() != StateClosed {
		t.Fatalf("expected StateClosed (counters should have reset), got %v", cb.State())
	}
}

func TestCountersResetOnFailure(t *testing.T) {
	now := time.Now()
	cb := newTestCB(defaultCfg(), &now)

	fail := errors.New("fail")
	// Trip to open
	for i := 0; i < 3; i++ {
		_ = cb.Execute(func() error { return fail })
	}

	// Advance past timeout → half-open
	now = now.Add(6 * time.Second)

	// 1 success in half-open (below successThreshold=2)
	_ = cb.Execute(func() error { return nil })

	if cb.State() != StateHalfOpen {
		t.Fatalf("expected StateHalfOpen after 1 success, got %v", cb.State())
	}

	// failure → back to open, counters reset
	_ = cb.Execute(func() error { return fail })

	if cb.State() != StateOpen {
		t.Fatalf("expected StateOpen after failure in half-open, got %v", cb.State())
	}

	// Advance past timeout again → half-open
	now = now.Add(6 * time.Second)

	// Need full successThreshold successes (counters were reset)
	for i := 0; i < 2; i++ {
		_ = cb.Execute(func() error { return nil })
	}

	if cb.State() != StateClosed {
		t.Fatalf("expected StateClosed after full success threshold, got %v", cb.State())
	}
}

func TestHalfOpen_OnlyOneProbeAllowed(t *testing.T) {
	now := time.Now()
	cb := newTestCB(defaultCfg(), &now)

	// Trip to Open.
	fail := errors.New("fail")
	for i := 0; i < 3; i++ {
		_ = cb.Execute(func() error { return fail })
	}

	// Advance past timeout so next Execute transitions to HalfOpen.
	now = now.Add(6 * time.Second)

	// Block the probe so concurrent goroutines can arrive while it is in-flight.
	probeStarted := make(chan struct{})
	probeRelease := make(chan struct{})

	var wg sync.WaitGroup
	var execCount atomic.Int32
	var rejectCount atomic.Int32

	// Launch the probe goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		err := cb.Execute(func() error {
			execCount.Add(1)
			close(probeStarted) // signal that the probe is running
			<-probeRelease      // block until released
			return nil
		})
		if err != nil {
			t.Errorf("probe goroutine got unexpected error: %v", err)
		}
	}()

	// Wait for the probe to actually start executing fn.
	<-probeStarted

	// Launch several concurrent goroutines — they should all be rejected.
	const concurrentRequests = 10
	for i := 0; i < concurrentRequests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := cb.Execute(func() error {
				execCount.Add(1)
				return nil
			})
			if errors.Is(err, ErrCircuitOpen) {
				rejectCount.Add(1)
			}
		}()
	}

	// Give goroutines time to hit the circuit breaker, then release the probe.
	time.Sleep(50 * time.Millisecond)
	close(probeRelease)
	wg.Wait()

	if got := execCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 fn execution (the probe), got %d", got)
	}
	if got := rejectCount.Load(); got != int32(concurrentRequests) {
		t.Fatalf("expected %d rejections, got %d", concurrentRequests, got)
	}
}

func TestIsFailureStatus(t *testing.T) {
	tests := []struct {
		name  string
		codes []int
		code  int
		want  bool
	}{
		{"default 500", nil, 500, true},
		{"default 503", nil, 503, true},
		{"default 404", nil, 404, false},
		{"default 429", nil, 429, false},
		{"default 200", nil, 200, false},
		{"configured listed", []int{502, 503}, 503, true},
		{"configured unlisted 5xx", []int{502, 503}, 500, false},
		{"configured 4xx", []int{429, 503}, 429, true},
		{"configured unlisted 4xx", []int{429, 503}, 404, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultCfg()
			cfg.FailureStatusCodes = tt.codes
			now := time.Now()
			cb := newTestCB(cfg, &now)
			if got := cb.IsFailureStatus(tt.code); got != tt.want {
				t.Errorf("IsFailureStatus(%d) with codes %v = %v, want %v", tt.code, tt.codes, got, tt.want)
			}
		})
	}
}
