package reflektor_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/sliverarmory/reflektor/bof"
)

const bofJobsChildEnv = "REFLEKTOR_BOF_JOBS_CHILD"

// TestBOFJobs exercises the public job API against native BOFs. The process
// boundary is a watchdog: a regression in native stop or cleanup must fail CI
// instead of leaving the test binary waiting indefinitely for native code.
func TestBOFJobs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBOFJobsChild$", "-test.count=1", "-test.v")
	command.Env = append(os.Environ(), bofJobsChildEnv+"=1")
	output, err := command.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("native BOF job child exceeded watchdog: %v\n%s", ctx.Err(), output)
	}
	if err != nil {
		t.Fatalf("native BOF job child: %v\n%s", err, output)
	}
	if !bytes.Contains(output, []byte("--- PASS: TestBOFJobsChild")) || bytes.Contains(output, []byte("--- SKIP:")) {
		t.Fatalf("native BOF job child did not execute every scenario\n%s", output)
	}
	t.Logf("native BOF job child:\n%s", output)
}

// Return silently during an ordinary package test; only the parent above runs
// native job scenarios, under its independently enforceable process deadline.
func TestBOFJobsChild(t *testing.T) {
	if os.Getenv(bofJobsChildEnv) != "1" {
		return
	}
	target, ok := nativeBOFTarget()
	if !ok {
		t.Fatalf("missing BOF fixture target for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	readFixture := func(name string) []byte {
		path := buildBOFSource(t, t.TempDir(), target, name, name+".c")
		image, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return image
	}
	asyncImage := readFixture("async_fixture")
	stopImage := readFixture("stop_fixture")
	t.Run("concurrent_output_replay_and_ack", func(t *testing.T) {
		testBOFJobsConcurrent(t, asyncImage)
	})
	t.Run("queued_input_copy_and_cancellation", func(t *testing.T) {
		testBOFJobsQueued(t, asyncImage)
	})
	t.Run("asynchronous_load_failure", testBOFJobsLoadFailure)
	t.Run("stop_during_load", func(t *testing.T) {
		testBOFJobsStopDuringLoad(t, asyncImage)
	})
	t.Run("cooperative_stop", func(t *testing.T) {
		testBOFJobsCooperativeStop(t, stopImage)
	})
	t.Run("nonpolling_stop_and_shutdown", func(t *testing.T) {
		testBOFJobsNonpolling(t, asyncImage)
	})
	t.Run("output_limit_keeps_native_image_alive", func(t *testing.T) {
		testBOFJobsOutputLimit(t, asyncImage)
	})
}

func newNativeBOFRunner(t *testing.T, options bof.RunnerOptions) *bof.Runner {
	t.Helper()
	runner, err := bof.NewRunner(options)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), asyncBOFWait)
		defer cancel()
		if err := runner.Shutdown(ctx); err != nil {
			t.Errorf("runner cleanup: %v", err)
		}
	})
	return runner
}

func nativeBOFJobOptions(t *testing.T) (*uint32, bof.JobOptions) {
	t.Helper()
	gate := new(uint32)
	t.Cleanup(func() { atomic.StoreUint32(gate, 1) })
	return gate, bof.JobOptions{LoadOptions: bof.LoadOptions{
		ResolveSymbol: func(imported bof.Import) (uintptr, bool, error) {
			if strings.Contains(imported.Name, "HostRelease") {
				return uintptr(unsafe.Pointer(gate)), true, nil
			}
			return 0, false, nil
		},
	}}
}

func startNativeBOFJob(t *testing.T, runner *bof.Runner, image, args []byte, options bof.JobOptions) *bof.Job {
	t.Helper()
	job, err := runner.Start(image, args, options)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if job.ID() == "" {
		t.Fatal("Start returned an empty job ID")
	}
	return job
}

func nativeBOFJobEvents(t *testing.T, job *bof.Job, after uint64, count int) ([]bof.Event, uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), asyncBOFWait)
	defer cancel()
	var events []bof.Event
	for len(events) < count {
		batch, err := job.ReadEvents(ctx, after)
		if err != nil {
			t.Fatalf("ReadEvents(%s, %d): %v", job.ID(), after, err)
		}
		for _, event := range batch.Events {
			if event.JobID != job.ID() || event.Sequence != after+1 {
				t.Fatalf("event identity/order: %#v after %d for %s", event, after, job.ID())
			}
			after = event.Sequence
			events = append(events, event)
		}
		if batch.Next != after {
			t.Fatalf("batch cursor = %d, want %d", batch.Next, after)
		}
	}
	return events, after
}

func waitNativeBOFJob(t *testing.T, job *bof.Job) (bof.Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), asyncBOFWait)
	defer cancel()
	result, err := job.Wait(ctx)
	if ctx.Err() != nil {
		t.Fatalf("job %s did not finish: %v", job.ID(), ctx.Err())
	}
	select {
	case <-job.Done():
	default:
		t.Fatal("Wait returned before Done closed")
	}
	if info := job.Snapshot(); info.State != bof.JobFinished || info.CleanupPending {
		t.Fatalf("finished job snapshot = %#v", info)
	}
	return result, err
}

func assertNativeBOFJobActive(t *testing.T, job *bof.Job) {
	t.Helper()
	select {
	case <-job.Done():
		t.Fatalf("job %s finished while its native gate remained closed", job.ID())
	default:
	}
}

func testBOFJobsConcurrent(t *testing.T, image []byte) {
	runner := newNativeBOFRunner(t, bof.RunnerOptions{MaxConcurrent: 2})
	gateA, optionsA := nativeBOFJobOptions(t)
	gateB, optionsB := nativeBOFJobOptions(t)
	a := startNativeBOFJob(t, runner, image, []byte{'A'}, optionsA)
	b := startNativeBOFJob(t, runner, image, []byte{'B'}, optionsB)
	if a.ID() == b.ID() {
		t.Fatal("concurrent jobs share an ID")
	}
	// Both native entries must emit before either gate opens. Merely returning
	// two job handles would not establish that the BOFs execute concurrently.
	aEvents, aCursor := nativeBOFJobEvents(t, a, 0, 2)
	bEvents, bCursor := nativeBOFJobEvents(t, b, 0, 2)
	for index, events := range [][]bof.Event{aEvents, bEvents} {
		marker := []byte{'A', 'B'}[index]
		if len(events) != 2 || events[0].Output == nil || events[1].Output == nil {
			t.Fatalf("job %c initial events = %#v", marker, events)
		}
		assertAsyncBOFStart(t, marker, *events[0].Output)
		if events[1].Output.Type != bof.OutputDefault || len(events[1].Output.Data) != 0 {
			t.Fatalf("job %c lost its empty output record: %#v", marker, events[1])
		}
	}
	assertNativeBOFJobActive(t, a)
	assertNativeBOFJobActive(t, b)

	replayed, _ := nativeBOFJobEvents(t, a, 0, 2)
	if !reflect.DeepEqual(replayed, aEvents) {
		t.Fatalf("replayed events differ: got %#v, want %#v", replayed, aEvents)
	}
	replayed[0].Output.Data[0] = 'X'
	again, _ := nativeBOFJobEvents(t, a, 0, 2)
	assertAsyncBOFStart(t, 'A', *again[0].Output)
	if err := a.Ack(aCursor); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if _, err := a.ReadEvents(context.Background(), 0); !errors.Is(err, bof.ErrCursorExpired) {
		t.Fatalf("read acknowledged cursor: %v, want ErrCursorExpired", err)
	}

	bDone := b.Done()
	atomic.StoreUint32(gateB, 1)
	// Simulate a host's ordinary sleep/check-in loop using the already obtained
	// completion channel. No Wait, ReadEvents, or other job operation pumps the
	// execution while B finishes and A remains active.
	sleepDeadline := time.Now().Add(asyncBOFWait)
sleeping:
	for {
		time.Sleep(10 * time.Millisecond)
		select {
		case <-bDone:
			break sleeping
		default:
		}
		if time.Now().After(sleepDeadline) {
			t.Fatal("native BOF did not complete while the host slept")
		}
	}
	if _, err := waitNativeBOFJob(t, b); err != nil {
		t.Fatalf("job B: %v", err)
	}
	assertNativeBOFJobActive(t, a)
	assertNativeBOFFinalEvents(t, b, bCursor, 'B')
	atomic.StoreUint32(gateA, 1)
	if _, err := waitNativeBOFJob(t, a); err != nil {
		t.Fatalf("job A: %v", err)
	}
	assertNativeBOFFinalEvents(t, a, aCursor, 'A')
	// Captured data outlives the mapped image and is unaffected by replay edits.
	assertAsyncBOFStart(t, 'A', *aEvents[0].Output)
	runtime.KeepAlive(gateA)
	runtime.KeepAlive(gateB)
}

func assertNativeBOFFinalEvents(t *testing.T, job *bof.Job, after uint64, marker byte) {
	t.Helper()
	events, cursor := nativeBOFJobEvents(t, job, after, 2)
	if len(events) != 2 || events[0].Output == nil || events[1].Result == nil {
		t.Fatalf("final events = %#v, want output then terminal result", events)
	}
	output := events[0].Output
	if output.Type != bof.OutputUTF8 || !bytes.Equal(output.Data, []byte{'F', marker, 0}) {
		t.Fatalf("final native output = %#v", output)
	}
	if events[1].Result.Err != nil {
		t.Fatalf("terminal event: %v", events[1].Result.Err)
	}
	if _, err := job.ReadEvents(context.Background(), cursor); !errors.Is(err, io.EOF) {
		t.Fatalf("read after terminal event = %v, want EOF", err)
	}
}

func testBOFJobsQueued(t *testing.T, image []byte) {
	runner := newNativeBOFRunner(t, bof.RunnerOptions{MaxConcurrent: 1, MaxQueued: 2})
	gateA, optionsA := nativeBOFJobOptions(t)
	gateB, optionsB := nativeBOFJobOptions(t)
	a := startNativeBOFJob(t, runner, image, []byte{'A'}, optionsA)
	nativeBOFJobEvents(t, a, 0, 2)
	imageCopy := append([]byte(nil), image...)
	args := []byte{'B'}
	b := startNativeBOFJob(t, runner, imageCopy, args, optionsB)
	c := startNativeBOFJob(t, runner, image, []byte{'B'}, optionsB)
	if b.Snapshot().State != bof.JobQueued || c.Snapshot().State != bof.JobQueued {
		t.Fatal("pending jobs entered before the active native BOF exited")
	}
	clear(imageCopy)
	args[0] = 'X'
	c.RequestStop()
	result, err := waitNativeBOFJob(t, c)
	if !errors.Is(err, bof.ErrJobCanceled) || !result.StopRequested || result.StopObserved {
		t.Fatalf("cancel queued job: result=%#v error=%v", result, err)
	}
	atomic.StoreUint32(gateA, 1)
	if _, err := waitNativeBOFJob(t, a); err != nil {
		t.Fatal(err)
	}
	events, cursor := nativeBOFJobEvents(t, b, 0, 2)
	if events[0].Output == nil {
		t.Fatalf("queued native job failed after caller changed input: %#v", events)
	}
	assertAsyncBOFStart(t, 'B', *events[0].Output)
	atomic.StoreUint32(gateB, 1)
	if _, err := waitNativeBOFJob(t, b); err != nil {
		t.Fatalf("copied job: %v", err)
	}
	assertNativeBOFFinalEvents(t, b, cursor, 'B')
	runtime.KeepAlive(gateA)
	runtime.KeepAlive(gateB)
}

func testBOFJobsLoadFailure(t *testing.T) {
	runner := newNativeBOFRunner(t, bof.RunnerOptions{MaxConcurrent: 1})
	// Nonempty input is admitted before the worker parses it. The parser error
	// belongs to the returned job rather than being a synchronous Start error.
	job := startNativeBOFJob(t, runner, []byte("not a native object file"), nil, bof.JobOptions{})
	result, err := waitNativeBOFJob(t, job)
	if err == nil || result.LoadError == nil || !errors.Is(err, result.LoadError) || result.ExecutionError != nil || result.CleanupError != nil {
		t.Fatalf("asynchronous load failure: result=%#v error=%v", result, err)
	}
	events, cursor := nativeBOFJobEvents(t, job, 0, 1)
	if len(events) != 1 || events[0].Output != nil || events[0].Result == nil || events[0].Result.LoadError == nil {
		t.Fatalf("load failure events = %#v, want one terminal load error", events)
	}
	if _, err := job.ReadEvents(context.Background(), cursor); !errors.Is(err, io.EOF) {
		t.Fatalf("read after load failure terminal event = %v, want EOF", err)
	}
}

func testBOFJobsStopDuringLoad(t *testing.T, image []byte) {
	runner := newNativeBOFRunner(t, bof.RunnerOptions{MaxConcurrent: 1})
	gate, options := nativeBOFJobOptions(t)
	// If a regression enters native code after cancellation, the fixture can
	// return immediately and expose that mistake through its output records.
	atomic.StoreUint32(gate, 1)
	entered := make(chan struct{})
	release := make(chan struct{})
	releaseValidator := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	t.Cleanup(releaseValidator)
	options.LoadOptions.ValidateImports = func([]bof.Import) error {
		close(entered)
		<-release
		return nil
	}
	job := startNativeBOFJob(t, runner, image, []byte{'A'}, options)
	select {
	case <-entered:
	case <-time.After(asyncBOFWait):
		t.Fatal("native loader did not reach ValidateImports")
	}
	job.RequestStop()
	if info := job.Snapshot(); info.State != bof.JobLoading || !info.StopRequested || info.StopObserved {
		t.Fatalf("stop during native load snapshot = %#v", info)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	_, err := job.Wait(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("job finished before its loader callback returned: %v", err)
	}
	releaseValidator()
	result, err := waitNativeBOFJob(t, job)
	if !errors.Is(err, bof.ErrJobCanceled) || !result.Canceled || !result.StopRequested || result.StopObserved || result.LoadError != nil || result.ExecutionError != nil || result.CleanupError != nil {
		t.Fatalf("stop during native load: result=%#v error=%v", result, err)
	}
	events, cursor := nativeBOFJobEvents(t, job, 0, 1)
	if len(events) != 1 || events[0].Output != nil || events[0].Result == nil || !errors.Is(events[0].Result.Err, bof.ErrJobCanceled) {
		t.Fatalf("canceled loading job emitted native output: %#v", events)
	}
	if _, err := job.ReadEvents(context.Background(), cursor); !errors.Is(err, io.EOF) {
		t.Fatalf("read after loading cancellation terminal event = %v, want EOF", err)
	}
	runtime.KeepAlive(gate)
}

func testBOFJobsCooperativeStop(t *testing.T, image []byte) {
	runner := newNativeBOFRunner(t, bof.RunnerOptions{MaxConcurrent: 1})
	job := startNativeBOFJob(t, runner, image, nil, bof.JobOptions{})
	events, cursor := nativeBOFJobEvents(t, job, 0, 1)
	if events[0].Output == nil || string(events[0].Output.Data) != "ready" {
		t.Fatalf("cooperative BOF readiness = %#v", events)
	}
	job.RequestStop()
	job.RequestStop()
	result, err := waitNativeBOFJob(t, job)
	if err != nil || !result.StopRequested || !result.StopObserved {
		t.Fatalf("cooperative stop: result=%#v error=%v", result, err)
	}
	final, _ := nativeBOFJobEvents(t, job, cursor, 2)
	if len(final) != 2 || final[0].Output == nil || string(final[0].Output.Data) != "stopped" || final[1].Result == nil {
		t.Fatalf("cooperative stop final events = %#v", final)
	}
}

func testBOFJobsNonpolling(t *testing.T, image []byte) {
	runner := newNativeBOFRunner(t, bof.RunnerOptions{MaxConcurrent: 2})
	gate, options := nativeBOFJobOptions(t)
	otherGate, otherOptions := nativeBOFJobOptions(t)
	job := startNativeBOFJob(t, runner, image, []byte{'A'}, options)
	_, cursor := nativeBOFJobEvents(t, job, 0, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	_, err := job.Wait(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait on nonpolling BOF = %v, want deadline", err)
	}
	assertNativeBOFJobActive(t, job)
	if job.Snapshot().StopRequested {
		t.Fatal("canceling Wait requested native cancellation")
	}
	job.RequestStop()
	// An ignored stop must not stall the host's registry or a different job.
	// This second native call completes while the first remains at its gate.
	atomic.StoreUint32(otherGate, 1)
	other := startNativeBOFJob(t, runner, image, []byte{'B'}, otherOptions)
	if _, err := waitNativeBOFJob(t, other); err != nil {
		t.Fatalf("second job while first ignores stop: %v", err)
	}
	otherEvents, _ := nativeBOFJobEvents(t, other, 0, 4)
	if len(otherEvents) != 4 || otherEvents[0].Output == nil || otherEvents[3].Result == nil {
		t.Fatalf("second job output while first ignores stop: %#v", otherEvents)
	}
	assertAsyncBOFStart(t, 'B', *otherEvents[0].Output)
	assertNativeBOFJobActive(t, job)
	ctx, cancel = context.WithTimeout(context.Background(), 25*time.Millisecond)
	err = runner.Shutdown(ctx)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown on nonpolling BOF = %v, want deadline", err)
	}
	assertNativeBOFJobActive(t, job)
	if _, err := runner.Start(image, []byte{'B'}, options); !errors.Is(err, bof.ErrRunnerClosed) {
		t.Fatalf("Start after shutdown = %v, want ErrRunnerClosed", err)
	}
	info := job.Snapshot()
	if !info.StopRequested || info.StopObserved {
		t.Fatalf("nonpolling job incorrectly observed stop: %#v", info)
	}
	atomic.StoreUint32(gate, 1)
	result, err := waitNativeBOFJob(t, job)
	if err != nil || !result.StopRequested || result.StopObserved {
		t.Fatalf("nonpolling natural completion: result=%#v error=%v", result, err)
	}
	assertNativeBOFFinalEvents(t, job, cursor, 'A')
	runtime.KeepAlive(gate)
	runtime.KeepAlive(otherGate)
}

func testBOFJobsOutputLimit(t *testing.T, image []byte) {
	runner := newNativeBOFRunner(t, bof.RunnerOptions{MaxConcurrent: 1, MaxOutputRecords: 1})
	gate, options := nativeBOFJobOptions(t)
	job := startNativeBOFJob(t, runner, image, []byte{'A'}, options)
	events, cursor := nativeBOFJobEvents(t, job, 0, 1)
	assertAsyncBOFStart(t, 'A', *events[0].Output)
	deadline := time.Now().Add(asyncBOFWait)
	for !job.Snapshot().StopRequested {
		if time.Now().After(deadline) {
			t.Fatal("native output overflow did not request cooperative stop")
		}
		time.Sleep(time.Millisecond)
	}
	assertNativeBOFJobActive(t, job)
	atomic.StoreUint32(gate, 1)
	result, err := waitNativeBOFJob(t, job)
	if !errors.Is(err, bof.ErrOutputLimit) || !errors.Is(result.OutputError, bof.ErrOutputLimit) || !result.StopRequested || result.StopObserved {
		t.Fatalf("native output overflow: result=%#v error=%v", result, err)
	}
	if result.DroppedRecords != 2 || result.DroppedBytes != 3 {
		t.Fatalf("dropped output = %d records/%d bytes, want 2/3", result.DroppedRecords, result.DroppedBytes)
	}
	final, _ := nativeBOFJobEvents(t, job, cursor, 1)
	if len(final) != 1 || final[0].Result == nil || !errors.Is(final[0].Result.Err, bof.ErrOutputLimit) {
		t.Fatalf("output overflow lost terminal result: %#v", final)
	}
	runtime.KeepAlive(gate)
}
