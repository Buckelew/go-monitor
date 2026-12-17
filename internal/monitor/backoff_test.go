package monitor

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackoffDelay(t *testing.T) {
	generic := errors.New("connection reset")
	gone := &StatusError{Code: 404, URL: "https://example.com"}
	blocked := &StatusError{Code: 429, URL: "https://example.com"}

	tests := []struct {
		name  string
		fails int
		err   error
		want  time.Duration
	}{
		{"first error waits 2s", 1, generic, 2 * time.Second},
		{"doubles per error", 3, generic, 8 * time.Second},
		{"caps at 2 minutes", 10, generic, 2 * time.Minute},
		{"429 uses the normal cap", 10, blocked, 2 * time.Minute},
		{"404 starts the same", 1, gone, 2 * time.Second},
		{"404 caps at 1 hour", 15, gone, time.Hour},
		{"huge counts do not overflow", 1000, gone, time.Hour},
		{"zero is treated as one", 0, generic, 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := backoffDelay(tt.fails, tt.err); got != tt.want {
				t.Errorf("backoffDelay(%d) = %v, want %v", tt.fails, got, tt.want)
			}
		})
	}
}

type stubTask struct {
	id  int32
	err error
}

func (s *stubTask) ID() int32          { return s.id }
func (s *stubTask) Platform() Platform { return Shopify }
func (s *stubTask) Type() TaskType     { return Search }
func (s *stubTask) IsEnabled() bool    { return true }
func (s *stubTask) Run(context.Context) (*TaskResult, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &TaskResult{Success: true}, nil
}

func newStubRunner(tasks ...Task) *platformRunner {
	var last, attempt atomic.Int64
	return &platformRunner{
		platform:    Shopify,
		tasks:       tasks,
		lastRun:     make(map[int32]time.Time),
		notFirst:    make(map[int32]bool),
		fails:       make(map[int32]int),
		interval:    make(map[int32]time.Duration),
		notBefore:   make(map[int32]time.Time),
		inFlight:    make(map[int32]bool),
		lastSuccess: &last,
		lastAttempt: &attempt,
	}
}

func TestNextEligibleSkipsBackingOffTask(t *testing.T) {
	a, b := &stubTask{id: 1}, &stubTask{id: 2}
	r := newStubRunner(a, b)
	r.notBefore[1] = time.Now().Add(time.Minute)

	if got := r.nextEligible(); got == nil || got.ID() != 2 {
		t.Fatalf("nextEligible() = %v, want task 2", got)
	}
	if got := r.nextEligible(); got != nil {
		t.Fatalf("nextEligible() = task %d, want nil (1 backing off, 2 ran just now)", got.ID())
	}
}

func TestNextEligibleNeverDispatchesATaskTwice(t *testing.T) {
	a := &stubTask{id: 1}
	r := newStubRunner(a)

	if got := r.nextEligible(); got == nil {
		t.Fatal("want task 1")
	}
	r.lastRun[1] = time.Time{} // its cycle time has passed, but the run is still going
	if got := r.nextEligible(); got != nil {
		t.Fatal("task 1 dispatched while its run is in flight")
	}
	r.recordResult(1, nil)
	if got := r.nextEligible(); got == nil {
		t.Fatal("task 1 not dispatched after its run finished")
	}
}

func TestNextInterval(t *testing.T) {
	limited := &StatusError{Code: 429}
	tests := []struct {
		name    string
		current time.Duration
		err     error
		want    time.Duration
	}{
		{"starts at 3s", 0, nil, time.Duration(float64(pollStart) * pollSpeedUp)},
		{"success speeds up 3%", 10 * time.Second, nil, 9700 * time.Millisecond},
		{"never faster than 1s", 1010 * time.Millisecond, nil, time.Second},
		{"429 halves the pace", 3 * time.Second, limited, 6 * time.Second},
		{"never slower than 60s", 40 * time.Second, limited, time.Minute},
		{"other errors leave it alone", 5 * time.Second, &StatusError{Code: 404}, 5 * time.Second},
		{"network errors leave it alone", 5 * time.Second, errors.New("reset"), 5 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextInterval(tt.current, tt.err); got != tt.want {
				t.Errorf("nextInterval(%v) = %v, want %v", tt.current, got, tt.want)
			}
		})
	}
}

func TestRateLimitSlowsPaceWithoutBackoff(t *testing.T) {
	r := newStubRunner(&stubTask{id: 3})
	for i := 0; i < 3; i++ {
		r.recordResult(3, &StatusError{Code: 429})
	}
	if r.interval[3] != 24*time.Second {
		t.Fatalf("interval = %v, want 24s after three 429s from 3s", r.interval[3])
	}
	if r.fails[3] != 0 || !r.notBefore[3].IsZero() {
		t.Fatal("a 429 must not start the error backoff")
	}
	// Due only after its interval has passed since the last dispatch.
	r.lastRun[3] = time.Now().Add(-10 * time.Second)
	if r.nextEligible() != nil {
		t.Fatal("dispatched before its 24s interval")
	}
	r.lastRun[3] = time.Now().Add(-25 * time.Second)
	if r.nextEligible() == nil {
		t.Fatal("not dispatched after its interval")
	}
}

func TestPaceRecoversAfterRateLimit(t *testing.T) {
	r := newStubRunner(&stubTask{id: 4})
	r.recordResult(4, &StatusError{Code: 429}) // 6s
	n := 0
	for r.interval[4] > pollStart {
		r.recordResult(4, nil)
		n++
	}
	if n > 30 {
		t.Fatalf("took %d successes to recover from one 429, want about 23", n)
	}
}

func TestFailureCountAndReset(t *testing.T) {
	task := &stubTask{id: 7, err: errors.New("connection reset")}
	r := newStubRunner(task)

	// insertTaskRun needs a database; exercise the bookkeeping directly.
	for i := 0; i < 3; i++ {
		r.recordResult(task.ID(), task.err)
	}
	if r.fails[7] != 3 {
		t.Fatalf("fails = %d, want 3", r.fails[7])
	}
	if wait := time.Until(r.notBefore[7]); wait < 7*time.Second || wait > 8*time.Second {
		t.Fatalf("notBefore in %v, want ~8s", wait)
	}

	if _, first := r.recordResult(task.ID(), nil); !first {
		t.Fatal("first success not reported as first")
	}
	if _, first := r.recordResult(task.ID(), nil); first {
		t.Fatal("second success reported as first")
	}
	if _, ok := r.fails[7]; ok {
		t.Fatal("fails not cleared after success")
	}
	if _, ok := r.notBefore[7]; ok {
		t.Fatal("notBefore not cleared after success")
	}
	if r.lastSuccess.Load() == 0 || r.lastAttempt.Load() == 0 {
		t.Fatal("lastSuccess or lastAttempt not set")
	}
}
