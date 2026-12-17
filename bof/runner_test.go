package bof

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sliverarmory/reflektor/internal/bofloader"
)

type runnerTestLoader struct {
	run   func([]byte, func(bofloader.Output), <-chan struct{}, func()) error
	close func() error
}

func (loader *runnerTestLoader) Execute(args []byte) ([]bofloader.Output, error) {
	var outputs []bofloader.Output
	err := loader.ExecuteWithOptions(args, func(output bofloader.Output) { outputs = append(outputs, output) }, nil)
	return outputs, err
}
func (loader *runnerTestLoader) ExecuteWithOptions(args []byte, emit func(bofloader.Output), stop <-chan struct{}) error {
	return loader.ExecuteWithObservation(args, emit, stop, nil)
}
func (loader *runnerTestLoader) ExecuteWithObservation(args []byte, emit func(bofloader.Output), stop <-chan struct{}, observed func()) error {
	if loader.run != nil {
		return loader.run(args, emit, stop, observed)
	}
	return nil
}
func (loader *runnerTestLoader) Close() error {
	if loader.close != nil {
		return loader.close()
	}
	return nil
}

func runnerTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}
func runnerTestGate(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	return gate, release
}
func runnerTestReceive(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-runnerTestContext(t).Done():
		t.Fatal("timed out waiting for test handshake")
	}
}
func runnerTestNew(t *testing.T, options RunnerOptions, loader *runnerTestLoader) *Runner {
	t.Helper()
	runner, err := NewRunner(options)
	if err != nil {
		t.Fatal(err)
	}
	runner.load = func([]byte, LoadOptions) (*Object, error) { return &Object{loader: loader}, nil }
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner.Shutdown(ctx); err != nil {
			t.Errorf("runner cleanup: %v", err)
		}
	})
	return runner
}
func runnerTestStart(t *testing.T, runner *Runner, image, args []byte) *Job {
	t.Helper()
	job, err := runner.Start(image, args, JobOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return job
}
func runnerTestWait(t *testing.T, job *Job) (Result, error) {
	t.Helper()
	result, err := job.Wait(runnerTestContext(t))
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("job did not finish")
	}
	return result, err
}

func TestRunnerRejectsInvalidLimitsAndInputs(t *testing.T) {
	for _, options := range []RunnerOptions{
		{MaxConcurrent: -1}, {MaxQueued: -1}, {MaxJobs: -1},
		{MaxInputBytes: -1}, {MaxOutputBytes: -1}, {MaxOutputRecords: -1},
	} {
		if _, err := NewRunner(options); err == nil {
			t.Fatalf("accepted invalid options: %+v", options)
		}
	}
	runner := runnerTestNew(t, RunnerOptions{}, &runnerTestLoader{})
	if _, err := runner.Start(nil, nil, JobOptions{}); err == nil {
		t.Fatal("accepted an empty image")
	}
	if _, err := runner.Start([]byte{1}, make([]byte, maxArgumentBufferSize+1), JobOptions{}); err == nil {
		t.Fatal("accepted oversized arguments")
	}
	if err := runner.Forget("missing"); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("Forget missing: %v", err)
	}
	if len(runner.List()) != 0 {
		t.Fatal("invalid starts retained jobs")
	}
}

func TestRunnerAdmissionQueueAndRetention(t *testing.T) {
	entered := make(chan struct{})
	var executions atomic.Int32
	var gate <-chan struct{}
	loader := &runnerTestLoader{run: func(_ []byte, _ func(bofloader.Output), _ <-chan struct{}, _ func()) error {
		if executions.Add(1) == 1 {
			close(entered)
		}
		<-gate
		return nil
	}}
	runner := runnerTestNew(t, RunnerOptions{MaxConcurrent: 1, MaxQueued: 1, MaxJobs: 2}, loader)
	gate, release := runnerTestGate(t)
	first := runnerTestStart(t, runner, []byte{1}, nil)
	runnerTestReceive(t, entered)
	second := runnerTestStart(t, runner, []byte{2}, nil)
	if second.Snapshot().State != JobQueued {
		t.Fatal("second job is not queued")
	}
	if _, err := runner.Start([]byte{3}, nil, JobOptions{}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("capacity: %v", err)
	}
	if err := runner.Forget(first.ID()); !errors.Is(err, ErrJobActive) {
		t.Fatalf("Forget active: %v", err)
	}
	second.RequestStop()
	second.RequestStop()
	result, err := runnerTestWait(t, second)
	if !errors.Is(err, ErrJobCanceled) || !result.Canceled || result.StopObserved {
		t.Fatalf("queued cancellation: %+v, %v", result, err)
	}
	if executions.Load() != 1 {
		t.Fatal("canceled queued job executed")
	}
	// Completed handles count against MaxJobs until explicitly forgotten.
	if _, err := runner.Start([]byte{3}, nil, JobOptions{}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("retention limit: %v", err)
	}
	if err := runner.Forget(second.ID()); err != nil {
		t.Fatal(err)
	}
	if _, ok := runner.Get(second.ID()); ok {
		t.Fatal("forgotten job remains registered")
	}
	third := runnerTestStart(t, runner, []byte{3}, nil)
	if third.ID() == first.ID() || third.ID() == second.ID() {
		t.Fatal("job ID reused")
	}
	listed := runner.List()
	if len(listed) != 2 || listed[0].ID >= listed[1].ID {
		t.Fatalf("List: %+v", listed)
	}
	release()
	if _, err := runnerTestWait(t, first); err != nil {
		t.Fatal(err)
	}
	if _, err := runnerTestWait(t, third); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerInputBudgetIsReleased(t *testing.T) {
	entered := make(chan struct{}, 2)
	var gate <-chan struct{}
	runner := runnerTestNew(t, RunnerOptions{MaxInputBytes: 4}, &runnerTestLoader{run: func(_ []byte, _ func(bofloader.Output), _ <-chan struct{}, _ func()) error {
		entered <- struct{}{}
		<-gate
		return nil
	}})
	gate, release := runnerTestGate(t)
	first := runnerTestStart(t, runner, []byte{1, 2}, []byte{3, 4})
	runnerTestReceive(t, entered)
	if _, err := runner.Start([]byte{1}, nil, JobOptions{}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("input budget: %v", err)
	}
	release()
	if _, err := runnerTestWait(t, first); err != nil {
		t.Fatal(err)
	}
	second := runnerTestStart(t, runner, []byte{1, 2}, []byte{3, 4})
	if _, err := runnerTestWait(t, second); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerCopiesInputsBeforeReturning(t *testing.T) {
	entered := make(chan struct{})
	runner := runnerTestNew(t, RunnerOptions{}, &runnerTestLoader{})
	gate, release := runnerTestGate(t)
	runner.load = func(image []byte, _ LoadOptions) (*Object, error) {
		close(entered)
		<-gate
		if !bytes.Equal(image, []byte("image")) {
			return nil, fmt.Errorf("image changed: %q", image)
		}
		return &Object{loader: &runnerTestLoader{run: func(args []byte, _ func(bofloader.Output), _ <-chan struct{}, _ func()) error {
			if !bytes.Equal(args, []byte("args")) {
				return fmt.Errorf("args changed: %q", args)
			}
			return nil
		}}}, nil
	}
	image, args := []byte("image"), []byte("args")
	job := runnerTestStart(t, runner, image, args)
	runnerTestReceive(t, entered)
	clear(image)
	clear(args)
	runtime.GC()
	release()
	if _, err := runnerTestWait(t, job); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerStopDuringLoadingSkipsExecution(t *testing.T) {
	entered := make(chan struct{})
	var executed, closed atomic.Int32
	runner := runnerTestNew(t, RunnerOptions{}, &runnerTestLoader{})
	gate, release := runnerTestGate(t)
	runner.load = func([]byte, LoadOptions) (*Object, error) {
		close(entered)
		<-gate
		return &Object{loader: &runnerTestLoader{
			run:   func([]byte, func(bofloader.Output), <-chan struct{}, func()) error { executed.Add(1); return nil },
			close: func() error { closed.Add(1); return nil },
		}}, nil
	}
	job := runnerTestStart(t, runner, []byte{1}, nil)
	runnerTestReceive(t, entered)
	job.RequestStop()
	if job.Snapshot().State != JobLoading {
		t.Fatal("job falsely finished while loading")
	}
	select {
	case <-job.Done():
		t.Fatal("Done closed while loader active")
	default:
	}
	release()
	result, err := runnerTestWait(t, job)
	if !errors.Is(err, ErrJobCanceled) || !result.Canceled {
		t.Fatalf("loading stop: %+v, %v", result, err)
	}
	if executed.Load() != 0 || closed.Load() != 1 {
		t.Fatalf("executed=%d closed=%d", executed.Load(), closed.Load())
	}
}

func TestRunnerWaitDeadlineDoesNotStopNativeExecution(t *testing.T) {
	entered := make(chan struct{})
	var gate <-chan struct{}
	runner := runnerTestNew(t, RunnerOptions{}, &runnerTestLoader{run: func([]byte, func(bofloader.Output), <-chan struct{}, func()) error {
		close(entered)
		<-gate
		return nil
	}})
	gate, release := runnerTestGate(t)
	job := runnerTestStart(t, runner, []byte{1}, nil)
	runnerTestReceive(t, entered)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := job.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait deadline: %v", err)
	}
	if job.Snapshot().StopRequested {
		t.Fatal("Wait requested stop")
	}
	job.RequestStop()
	info := job.Snapshot()
	if info.State != JobRunning || !info.StopRequested || info.StopObserved {
		t.Fatalf("non-polling stop status: %+v", info)
	}
	select {
	case <-job.Done():
		t.Fatal("stop falsely completed native execution")
	default:
	}
	release()
	result, err := runnerTestWait(t, job)
	if err != nil || result.Canceled || !result.StopRequested || result.StopObserved {
		t.Fatalf("non-polling result: %+v, %v", result, err)
	}
}

func TestRunnerOutputLimitsAreStickyAndReserveCompletion(t *testing.T) {
	for _, test := range []struct {
		name          string
		options       RunnerOptions
		first, second []byte
		ack           bool
	}{
		{"bytes", RunnerOptions{MaxOutputBytes: 2}, []byte("aa"), []byte("b"), true},
		{"empty_records", RunnerOptions{MaxOutputRecords: 1}, nil, nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			overflowed, emitted := make(chan struct{}), make(chan struct{})
			var next, finish <-chan struct{}
			runner := runnerTestNew(t, test.options, &runnerTestLoader{run: func(_ []byte, emit func(bofloader.Output), _ <-chan struct{}, _ func()) error {
				emit(bofloader.Output{Type: -7, Data: test.first})
				emit(bofloader.Output{Data: test.second})
				close(overflowed)
				<-next
				emit(bofloader.Output{Data: []byte("z")})
				close(emitted)
				<-finish
				return nil
			}})
			next, advance := runnerTestGate(t)
			finish, release := runnerTestGate(t)
			job := runnerTestStart(t, runner, []byte{1}, nil)
			runnerTestReceive(t, overflowed)
			if info := job.Snapshot(); info.State != JobRunning || !info.StopRequested || info.DroppedRecords != 1 {
				t.Fatalf("overflow status: %+v", info)
			}
			select {
			case <-job.Done():
				t.Fatal("overflow falsely completed native execution")
			default:
			}
			cursor := uint64(0)
			if test.ack {
				batch, err := job.ReadEvents(runnerTestContext(t), 0)
				if err != nil || len(batch.Events) != 1 {
					t.Fatalf("first output: %+v, %v", batch, err)
				}
				cursor = batch.Next
				if err := job.Ack(cursor); err != nil {
					t.Fatal(err)
				}
			}
			advance()
			runnerTestReceive(t, emitted)
			release()
			result, err := runnerTestWait(t, job)
			if !errors.Is(err, ErrOutputLimit) || result.DroppedRecords != 2 || result.DroppedBytes != uint64(len(test.second)+1) {
				t.Fatalf("overflow result: %+v, %v", result, err)
			}
			batch, err := job.ReadEvents(runnerTestContext(t), cursor)
			if err != nil || !batch.Done || len(batch.Events) == 0 || batch.Events[len(batch.Events)-1].Result == nil {
				t.Fatalf("reserved terminal event: %+v, %v", batch, err)
			}
			if batch.Events[len(batch.Events)-1].Result.DroppedRecords != 2 {
				t.Fatal("terminal event lost drop counters")
			}
		})
	}
}

func TestRunnerEventPagingReplayAndAcknowledgment(t *testing.T) {
	runner := runnerTestNew(t, RunnerOptions{}, &runnerTestLoader{run: func(_ []byte, emit func(bofloader.Output), _ <-chan struct{}, _ func()) error {
		for i := 0; i < 130; i++ {
			data := []byte{byte(i)}
			emit(bofloader.Output{Type: -7, Data: data})
			data[0] = 0xff
		}
		return nil
	}})
	job := runnerTestStart(t, runner, []byte{1}, nil)
	if _, err := runnerTestWait(t, job); err != nil {
		t.Fatal(err)
	}
	ctx := runnerTestContext(t)
	first, err := job.ReadEvents(ctx, 0)
	if err != nil || len(first.Events) != 128 || first.Next != 128 || !first.Done {
		t.Fatalf("first page: len=%d next=%d done=%v err=%v", len(first.Events), first.Next, first.Done, err)
	}
	for i, event := range first.Events {
		if event.JobID != job.ID() || event.Sequence != uint64(i+1) || event.Output == nil || event.Result != nil || event.Output.Type != -7 || !bytes.Equal(event.Output.Data, []byte{byte(i)}) {
			t.Fatalf("event %d: %+v", i, event)
		}
	}
	first.Events[0].Output.Data[0] = 42
	first.Events[0].Output.Type = 9
	replay, err := job.ReadEvents(ctx, 0)
	if err != nil || replay.Events[0].Output.Data[0] != 0 || replay.Events[0].Output.Type != -7 {
		t.Fatal("reader mutated retained output")
	}
	if err := job.Ack(128); err != nil {
		t.Fatal(err)
	}
	if err := job.Ack(1); err != nil {
		t.Fatalf("old acknowledgment: %v", err)
	}
	if _, err := job.ReadEvents(ctx, 0); !errors.Is(err, ErrCursorExpired) {
		t.Fatalf("expired cursor: %v", err)
	}
	last, err := job.ReadEvents(ctx, 128)
	if err != nil || len(last.Events) != 3 || last.Next != 131 || last.Events[2].Result == nil {
		t.Fatalf("last page: %+v, %v", last, err)
	}
	last.Events[2].Result.Err = errors.New("reader mutation")
	if _, err := runnerTestWait(t, job); err != nil {
		t.Fatalf("reader mutated result: %v", err)
	}
	if _, err := job.ReadEvents(ctx, 132); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("future cursor: %v", err)
	}
	if err := job.Ack(132); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("future acknowledgment: %v", err)
	}
	if err := job.Ack(131); err != nil {
		t.Fatal(err)
	}
	if _, err := job.ReadEvents(ctx, 131); !errors.Is(err, io.EOF) {
		t.Fatalf("end of stream: %v", err)
	}
	if _, err := runnerTestWait(t, job); err != nil {
		t.Fatalf("Wait after final acknowledgment: %v", err)
	}
}

func TestRunnerAcknowledgmentReusesOutputCapacity(t *testing.T) {
	first := make(chan struct{})
	var next <-chan struct{}
	runner := runnerTestNew(t, RunnerOptions{MaxOutputBytes: 1, MaxOutputRecords: 1}, &runnerTestLoader{run: func(_ []byte, emit func(bofloader.Output), _ <-chan struct{}, _ func()) error {
		emit(bofloader.Output{Data: []byte("a")})
		close(first)
		<-next
		emit(bofloader.Output{Data: []byte("b")})
		return nil
	}})
	next, advance := runnerTestGate(t)
	job := runnerTestStart(t, runner, []byte{1}, nil)
	runnerTestReceive(t, first)
	batch, err := job.ReadEvents(runnerTestContext(t), 0)
	if err != nil || len(batch.Events) != 1 {
		t.Fatalf("first event: %+v, %v", batch, err)
	}
	if err := job.Ack(batch.Next); err != nil {
		t.Fatal(err)
	}
	advance()
	if _, err := runnerTestWait(t, job); err != nil {
		t.Fatal(err)
	}
	batch, err = job.ReadEvents(runnerTestContext(t), batch.Next)
	if err != nil || len(batch.Events) != 2 || string(batch.Events[0].Output.Data) != "b" {
		t.Fatalf("reused output capacity: %+v, %v", batch, err)
	}
}

func TestRunnerShutdownTimeoutRetainsActiveJobs(t *testing.T) {
	entered := make(chan struct{})
	var gate <-chan struct{}
	var closes atomic.Int32
	runner := runnerTestNew(t, RunnerOptions{MaxConcurrent: 1}, &runnerTestLoader{
		run: func([]byte, func(bofloader.Output), <-chan struct{}, func()) error {
			close(entered)
			<-gate
			return nil
		},
		close: func() error { closes.Add(1); return nil },
	})
	gate, release := runnerTestGate(t)
	active := runnerTestStart(t, runner, []byte{1}, nil)
	runnerTestReceive(t, entered)
	pending := runnerTestStart(t, runner, []byte{2}, nil)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := runner.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown deadline: %v", err)
	}
	if _, err := runner.Start([]byte{3}, nil, JobOptions{}); !errors.Is(err, ErrRunnerClosed) {
		t.Fatalf("start after Shutdown: %v", err)
	}
	if _, err := runnerTestWait(t, pending); !errors.Is(err, ErrJobCanceled) {
		t.Fatalf("queued shutdown cancellation: %v", err)
	}
	if _, ok := runner.Get(active.ID()); !ok {
		t.Fatal("timed out shutdown forgot active job")
	}
	if closes.Load() != 0 {
		t.Fatal("closed image while native code remained active")
	}
	if info := active.Snapshot(); info.State != JobRunning || !info.StopRequested {
		t.Fatalf("active shutdown state: %+v", info)
	}
	release()
	if _, err := runnerTestWait(t, active); err != nil {
		t.Fatal(err)
	}
	if err := runner.Shutdown(runnerTestContext(t)); err != nil {
		t.Fatal(err)
	}
	if closes.Load() != 1 {
		t.Fatalf("cleanup count: %d", closes.Load())
	}
}

func TestRunnerConcurrentAdmissionAndShutdown(t *testing.T) {
	runner := runnerTestNew(t, RunnerOptions{MaxConcurrent: 2}, &runnerTestLoader{})
	start := make(chan struct{})
	jobs := make(chan *Job, 32)
	failures := make(chan error, 33)
	var calls sync.WaitGroup
	for i := 0; i < 32; i++ {
		calls.Add(1)
		go func() {
			defer calls.Done()
			<-start
			job, err := runner.Start([]byte{1}, nil, JobOptions{})
			if err == nil {
				jobs <- job
			} else if !errors.Is(err, ErrRunnerClosed) {
				failures <- err
			}
		}()
	}
	calls.Add(1)
	ctx := runnerTestContext(t)
	go func() {
		defer calls.Done()
		<-start
		if err := runner.Shutdown(ctx); err != nil {
			failures <- err
		}
	}()
	close(start)
	calls.Wait()
	close(jobs)
	close(failures)
	for err := range failures {
		t.Errorf("concurrent admission/shutdown: %v", err)
	}
	for job := range jobs {
		result, err := runnerTestWait(t, job)
		if err != nil && !errors.Is(err, ErrJobCanceled) {
			t.Fatalf("accepted job: %+v, %v", result, err)
		}
		if job.Snapshot().State != JobFinished {
			t.Fatal("shutdown left accepted job active")
		}
	}
}

func TestRunnerCleanupFailuresRemainOwnedAndRetryable(t *testing.T) {
	cleanupErr := errors.New("test cleanup failure")
	var attempts atomic.Int32
	runner := runnerTestNew(t, RunnerOptions{}, &runnerTestLoader{close: func() error {
		if attempts.Add(1) < 3 {
			return cleanupErr
		}
		return nil
	}})
	job := runnerTestStart(t, runner, []byte{1}, nil)
	result, err := runnerTestWait(t, job)
	if !errors.Is(err, cleanupErr) || !errors.Is(result.CleanupError, cleanupErr) || !job.Snapshot().CleanupPending {
		t.Fatalf("initial cleanup failure: %+v, %v", result, err)
	}
	if err := runner.Forget(job.ID()); !errors.Is(err, cleanupErr) {
		t.Fatalf("failed cleanup retry: %v", err)
	}
	if _, ok := runner.Get(job.ID()); !ok {
		t.Fatal("failed retry dropped ownership")
	}
	if err := runner.Forget(job.ID()); err != nil {
		t.Fatalf("successful cleanup retry: %v", err)
	}
	if job.Snapshot().CleanupPending || attempts.Load() != 3 {
		t.Fatalf("retry status: %+v, attempts=%d", job.Snapshot(), attempts.Load())
	}
	if _, ok := runner.Get(job.ID()); ok {
		t.Fatal("forgotten job remains registered")
	}
	if _, err := runnerTestWait(t, job); !errors.Is(err, cleanupErr) {
		t.Fatalf("historical result rewritten: %v", err)
	}
}

func TestRunnerReportsLoadExecutionAndCallbackFailures(t *testing.T) {
	failure := errors.New("test execution error")
	for _, phase := range []string{"load_error", "load_panic", "execution_error", "execution_panic"} {
		t.Run(phase, func(t *testing.T) {
			var closed atomic.Int32
			loader := &runnerTestLoader{
				run: func(_ []byte, emit func(bofloader.Output), _ <-chan struct{}, _ func()) error {
					emit(bofloader.Output{Type: OutputError, Data: []byte("partial")})
					if phase == "execution_panic" {
						panic("execution callback")
					}
					return failure
				},
				close: func() error { closed.Add(1); return nil },
			}
			runner := runnerTestNew(t, RunnerOptions{}, loader)
			if strings.HasPrefix(phase, "load_") {
				runner.load = func([]byte, LoadOptions) (*Object, error) {
					if phase == "load_panic" {
						panic("import callback")
					}
					return nil, failure
				}
			}
			job := runnerTestStart(t, runner, []byte{1}, nil)
			result, err := runnerTestWait(t, job)
			if err == nil {
				t.Fatal("lost worker failure")
			}
			if strings.HasSuffix(phase, "panic") && !strings.Contains(err.Error(), "callback panic") {
				t.Fatalf("panic result: %v", err)
			}
			if strings.HasSuffix(phase, "error") && !errors.Is(err, failure) {
				t.Fatalf("error identity: %v", err)
			}
			batch, readErr := job.ReadEvents(runnerTestContext(t), 0)
			if readErr != nil || !batch.Done {
				t.Fatalf("failure events: %+v, %v", batch, readErr)
			}
			if strings.HasPrefix(phase, "load_") {
				if result.LoadError == nil || result.ExecutionError != nil || len(batch.Events) != 1 || closed.Load() != 0 {
					t.Fatalf("load result: %+v", result)
				}
			} else {
				if result.ExecutionError == nil || result.LoadError != nil || len(batch.Events) != 2 || closed.Load() != 1 {
					t.Fatalf("execution result: %+v", result)
				}
				if batch.Events[0].Output == nil || string(batch.Events[0].Output.Data) != "partial" {
					t.Fatal("lost output before terminal error")
				}
			}
			if batch.Events[len(batch.Events)-1].Result == nil {
				t.Fatal("failure has no terminal event")
			}
		})
	}
}

func TestRunnerCleanupRetryHonorsShutdownDeadline(t *testing.T) {
	cleanupErr := errors.New("first cleanup failed")
	entered := make(chan struct{})
	var gate <-chan struct{}
	var attempts atomic.Int32
	runner := runnerTestNew(t, RunnerOptions{}, &runnerTestLoader{close: func() error {
		switch attempts.Add(1) {
		case 1:
			return cleanupErr
		case 2:
			close(entered)
			<-gate
		}
		return nil
	}})
	gate, release := runnerTestGate(t)
	job := runnerTestStart(t, runner, []byte{1}, nil)
	if _, err := runnerTestWait(t, job); !errors.Is(err, cleanupErr) {
		t.Fatalf("first cleanup: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- runner.Shutdown(ctx) }()
	runnerTestReceive(t, entered)
	forgetDone := make(chan error, 1)
	go func() { forgetDone <- runner.Forget(job.ID()) }()
	select {
	case err := <-shutdownDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown cleanup deadline: %v", err)
		}
	case <-runnerTestContext(t).Done():
		t.Fatal("Shutdown blocked beyond its cleanup deadline")
	}
	if attempts.Load() != 2 || !job.Snapshot().CleanupPending {
		t.Fatalf("retry ownership: attempts=%d snapshot=%+v", attempts.Load(), job.Snapshot())
	}
	if _, ok := runner.Get(job.ID()); !ok {
		t.Fatal("Forget dropped a cleanup still in progress")
	}
	select {
	case err := <-forgetDone:
		t.Fatalf("Forget returned before cleanup: %v", err)
	default:
	}
	release()
	select {
	case err := <-forgetDone:
		if err != nil {
			t.Fatalf("Forget after cleanup: %v", err)
		}
	case <-runnerTestContext(t).Done():
		t.Fatal("Forget did not finish after cleanup")
	}
	if err := runner.Shutdown(runnerTestContext(t)); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 2 || job.Snapshot().CleanupPending {
		t.Fatalf("coalesced cleanup: attempts=%d snapshot=%+v", attempts.Load(), job.Snapshot())
	}
}

func TestRunnerQueueLimitIndependentOfRegistry(t *testing.T) {
	entered := make(chan struct{}, 2)
	var gate <-chan struct{}
	runner := runnerTestNew(t, RunnerOptions{MaxConcurrent: 1, MaxQueued: 1, MaxJobs: 4}, &runnerTestLoader{run: func([]byte, func(bofloader.Output), <-chan struct{}, func()) error {
		entered <- struct{}{}
		<-gate
		return nil
	}})
	gate, release := runnerTestGate(t)
	first := runnerTestStart(t, runner, []byte{1}, nil)
	runnerTestReceive(t, entered)
	second := runnerTestStart(t, runner, []byte{2}, nil)
	if _, err := runner.Start([]byte{3}, nil, JobOptions{}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("queue capacity: %v", err)
	}
	if len(runner.List()) != 2 {
		t.Fatal("rejected admission left a job registered")
	}
	release()
	if _, err := runnerTestWait(t, first); err != nil {
		t.Fatal(err)
	}
	if _, err := runnerTestWait(t, second); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerStopObservationAndReadDeadline(t *testing.T) {
	entered, observed := make(chan struct{}), make(chan struct{})
	var gate <-chan struct{}
	runner := runnerTestNew(t, RunnerOptions{}, &runnerTestLoader{run: func(_ []byte, _ func(bofloader.Output), stop <-chan struct{}, onStop func()) error {
		close(entered)
		<-stop
		onStop()
		close(observed)
		<-gate
		return nil
	}})
	gate, release := runnerTestGate(t)
	job := runnerTestStart(t, runner, []byte{1}, nil)
	runnerTestReceive(t, entered)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := job.ReadEvents(ctx, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ReadEvents deadline: %v", err)
	}
	if job.Snapshot().StopRequested {
		t.Fatal("ReadEvents requested stop")
	}
	job.RequestStop()
	runnerTestReceive(t, observed)
	if info := job.Snapshot(); !info.StopRequested || !info.StopObserved || info.State != JobRunning {
		t.Fatalf("stop observation: %+v", info)
	}
	select {
	case <-job.Done():
		t.Fatal("observation falsely completed native execution")
	default:
	}
	release()
	result, err := runnerTestWait(t, job)
	if err != nil || !result.StopRequested || !result.StopObserved || result.Canceled {
		t.Fatalf("observed stop result: %+v, %v", result, err)
	}
}
