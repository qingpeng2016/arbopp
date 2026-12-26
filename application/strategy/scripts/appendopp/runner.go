// Package appendopp provides the in-memory worker for FB append opportunities.
package appendopp

import (
	"sync"
	"sync/atomic"
	"time"
)

// Execute runs one append attempt and returns the newly persisted opportunity
// number. It is deliberately a callback so the worker never owns exchange or
// database clients and never writes a disk log.
type Execute func() (arbOppNo string, ok bool)

// Signal is the single latest append opportunity waiting in memory.
type Signal struct {
	SourceArbOppNo string
	MapKey         string
	FBOutcomeIndex int
	FBBuyYes       bool
	FBPrice        float64
	FBQty          float64
	Execute        Execute
}

// Runner continuously consumes the newest signal. Publishing replaces an
// older unconsumed signal, which keeps the signal hot and prevents duplicate
// retrieval after a worker takes it.
type Runner struct {
	latest    atomic.Pointer[Signal]
	mu        sync.Mutex
	started   bool
	stop      chan struct{}
	done      chan struct{}
	onSuccess func(sourceArbOppNo, appendArbOppNo string)
}

func New(onSuccess func(sourceArbOppNo, appendArbOppNo string)) *Runner {
	return &Runner{onSuccess: onSuccess}
}

func (r *Runner) SetOnSuccess(onSuccess func(sourceArbOppNo, appendArbOppNo string)) {
	if r != nil {
		r.onSuccess = onSuccess
	}
}

// Publish atomically replaces the pending signal. A nil callback is ignored.
func (r *Runner) Publish(signal Signal) {
	if r == nil || signal.Execute == nil {
		return
	}
	r.latest.Store(&signal)
}

// Run starts the worker once. Scheduler calls this task once per configured
// interval, while the worker itself polls every 5ms to avoid a busy spin.
func (r *Runner) Run() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	r.stop = stop
	r.done = done
	r.started = true
	r.mu.Unlock()
	go r.loop(stop, done)
}

func (r *Runner) loop(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			signal := r.latest.Swap(nil)
			if signal == nil || signal.Execute == nil {
				continue
			}
			appendArbOppNo, ok := signal.Execute()
			if ok && r.onSuccess != nil && appendArbOppNo != "" {
				r.onSuccess(signal.SourceArbOppNo, appendArbOppNo)
			}
		}
	}
}

func (r *Runner) Stop() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if !r.started {
		r.mu.Unlock()
		return
	}
	r.started = false
	stop, done := r.stop, r.done
	r.mu.Unlock()
	close(stop)
	<-done
	r.latest.Store(nil)
}

// Pending reports whether a signal is currently waiting to be consumed.
func (r *Runner) Pending() bool {
	return r != nil && r.latest.Load() != nil
}
