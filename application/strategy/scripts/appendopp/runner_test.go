package appendopp

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunnerConsumesAndClearsSignal(t *testing.T) {
	var runs atomic.Int32
	done := make(chan string, 1)
	r := New(func(source, appended string) { done <- source + ":" + appended })
	r.Publish(Signal{SourceArbOppNo: "old", Execute: func() (string, bool) {
		runs.Add(1)
		return "new", true
	}})
	r.Run()
	defer r.Stop()
	select {
	case got := <-done:
		if got != "old:new" {
			t.Fatalf("success callback=%q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("append signal was not consumed")
	}
	if r.Pending() {
		t.Fatal("signal was not removed before execution completed")
	}
	if runs.Load() != 1 {
		t.Fatalf("runs=%d", runs.Load())
	}
}

func TestRunnerKeepsNewestPendingSignal(t *testing.T) {
	r := New(nil)
	r.Publish(Signal{SourceArbOppNo: "old", Execute: func() (string, bool) { return "old-new", true }})
	r.Publish(Signal{SourceArbOppNo: "latest", Execute: func() (string, bool) { return "latest-new", true }})
	if !r.Pending() {
		t.Fatal("expected pending signal")
	}
	var got string
	done := make(chan struct{})
	r.onSuccess = func(source, appended string) {
		got = source + ":" + appended
		close(done)
	}
	r.Run()
	defer r.Stop()
	select {
	case <-done:
		if got != "latest:latest-new" {
			t.Fatalf("got=%q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("latest signal was not consumed")
	}
}

func TestRunnerRemovesSignalBeforeExecuteAndRunsOnce(t *testing.T) {
	var runs atomic.Int32
	var enteredOnce sync.Once
	entered := make(chan struct{})
	release := make(chan struct{})
	r := New(nil)
	r.Publish(Signal{SourceArbOppNo: "source", Execute: func() (string, bool) {
		runs.Add(1)
		enteredOnce.Do(func() { close(entered) })
		<-release
		return "append", true
	}})
	r.Run()
	defer r.Stop()

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("append execution did not start")
	}
	if r.Pending() {
		t.Fatal("signal remained pending while append execution was running")
	}
	close(release)
	time.Sleep(50 * time.Millisecond)
	if got := runs.Load(); got != 1 {
		t.Fatalf("append execution ran %d times", got)
	}
}
