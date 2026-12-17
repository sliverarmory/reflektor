package bofloader

import (
	"bytes"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestStreamingExecutionContextDoesNotRetainOutput(t *testing.T) {
	var received []Output
	context := newExecutionContext(func(output Output) {
		received = append(received, output)
	}, false)
	data := []byte{0x41, 0x00, 0xff}
	context.appendOutput(-7, data)
	context.appendOutput(0, nil)
	data[0] = 0

	outputs, err := context.result()
	if err != nil || len(outputs) != 0 {
		t.Fatalf("streaming result = %#v, %v; want no retained outputs", outputs, err)
	}
	if len(received) != 2 || received[0].Type != -7 || !bytes.Equal(received[0].Data, []byte{0x41, 0x00, 0xff}) || received[1].Type != 0 || len(received[1].Data) != 0 {
		t.Fatalf("delivered outputs = %#v", received)
	}
}

func TestStreamingOutputCallbackPanicBecomesExecutionError(t *testing.T) {
	calls := 0
	context := newExecutionContext(func(Output) {
		calls++
		panic("sink failed")
	}, false)
	context.appendOutput(0, []byte("first"))
	context.appendOutput(0, []byte("second"))
	outputs, err := context.result()
	if calls != 1 || len(outputs) != 0 || err == nil || !strings.Contains(err.Error(), "sink failed") {
		t.Fatalf("result = %#v, %v; callback calls = %d", outputs, err, calls)
	}
}

func TestReflektorShouldStopUsesCurrentExecutionContext(t *testing.T) {
	if got := reflektorShouldStop(); got != 0 {
		t.Fatalf("poll without an execution = %d, want 0", got)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	stop := make(chan struct{})
	context := newExecutionContext(nil, false)
	context.stop = stop
	unregister, err := registerExecutionContext(context)
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	if got := reflektorShouldStop(); got != 0 {
		t.Fatalf("poll before stop = %d, want 0", got)
	}
	close(stop)
	if got := reflektorShouldStop(); got != 1 {
		t.Fatalf("poll after stop = %d, want 1", got)
	}
}

func TestStopRequestedLatchesOneShotSignal(t *testing.T) {
	stop := make(chan struct{}, 1)
	context := newExecutionContext(nil, false)
	context.stop = stop
	if context.stopRequested() {
		t.Fatal("stop requested before any signal")
	}
	stop <- struct{}{}
	if !context.stopRequested() || !context.stopRequested() {
		t.Fatal("stop request was not retained after one-shot signal")
	}
}

func TestReflektorShouldStopObservesOnlyWhenPolled(t *testing.T) {
	for _, signal := range []string{"close", "send"} {
		t.Run(signal, func(t *testing.T) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			stop := make(chan struct{}, 1)
			context := newExecutionContext(nil, false)
			context.stop = stop
			calls := 0
			context.onStopObserved = func() {
				calls++
				if !context.mu.TryLock() {
					t.Error("stop observer called while execution context lock is held")
				} else {
					context.mu.Unlock()
				}
				if !context.stopRequested() {
					t.Error("stop request was not latched before observer notification")
				}
			}
			unregister, err := registerExecutionContext(context)
			if err != nil {
				t.Fatal(err)
			}
			defer unregister()
			if got := reflektorShouldStop(); got != 0 || calls != 0 {
				t.Fatalf("poll before request = %d, notifications = %d", got, calls)
			}
			if signal == "close" {
				close(stop)
			} else {
				stop <- struct{}{}
			}
			if calls != 0 || context.stopSeen.Load() {
				t.Fatal("request was reported as observed before a poll")
			}
			for range 3 {
				if got := reflektorShouldStop(); got != 1 || calls != 1 {
					t.Fatalf("poll after request = %d, notifications = %d; want 1, 1", got, calls)
				}
			}
		})
	}
}

func TestStopObservationNotifiesOnceUnderConcurrentPolls(t *testing.T) {
	stop := make(chan struct{})
	close(stop)
	context := newExecutionContext(nil, false)
	context.stop = stop
	var calls atomic.Int32
	context.onStopObserved = func() { calls.Add(1) }
	var workers sync.WaitGroup
	for range 16 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if !context.stopRequested() {
				t.Error("closed stop channel was not observed")
			}
		}()
	}
	workers.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("observer notifications = %d, want 1", got)
	}
}

func TestStopObservationWithNilObserver(t *testing.T) {
	context := newExecutionContext(nil, false)
	if context.stopRequested() {
		t.Fatal("nil stop channel reported a request")
	}
	stop := make(chan struct{})
	close(stop)
	context.stop = stop
	if !context.stopRequested() || !context.stopRequested() {
		t.Fatal("nil observer prevented latching a stop request")
	}
}

func TestStopObserverPanicDoesNotSuppressStop(t *testing.T) {
	stop := make(chan struct{})
	close(stop)
	context := newExecutionContext(nil, false)
	context.stop = stop
	calls := 0
	context.onStopObserved = func() {
		calls++
		panic("observer failed")
	}
	if !context.stopRequested() || !context.stopRequested() {
		t.Fatal("observer panic suppressed the stop request")
	}
	_, err := context.result()
	if calls != 1 || err == nil || !strings.Contains(err.Error(), "BOF stop observer panic: observer failed") {
		t.Fatalf("result = %v, observer calls = %d; want panic error and one call", err, calls)
	}
}
