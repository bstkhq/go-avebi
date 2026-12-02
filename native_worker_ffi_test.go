//go:build amd64 || arm64

package avebi

import (
	"runtime"
	"testing"
	"time"
)

func TestFFmpegNativeWorkerPropagatesPanicAndRemainsReusable(t *testing.T) {
	marker := &struct{ message string }{"native operation panic"}
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"pointer", marker},
		{"string", "native operation panic"},
		{"nil", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := ffiNativeWorkerPool{idle: make(chan *ffiNativeWorker, 1)}
			worker := pool.acquire()
			defer worker.stop()
			var recovered any
			workerUnwound, callerUnwound, returnedNormally := false, false, false
			func() {
				defer func() { recovered = recover() }()
				defer func() { callerUnwound = true }()
				worker.run(func() {
					defer func() { workerUnwound = true }()
					panic(tc.value)
				})
				returnedNormally = true
			}()
			if returnedNormally || !workerUnwound || !callerUnwound {
				t.Fatal("panic did not unwind both operation and caller")
			}
			if tc.value == nil {
				if _, ok := recovered.(*runtime.PanicNilError); !ok {
					t.Fatalf("nil panic: got %T, want *runtime.PanicNilError", recovered)
				}
			} else if recovered != tc.value {
				t.Fatalf("panic value changed: got %#v, want %#v", recovered, tc.value)
			}

			// Recovery must neither poison this lease nor the next pool owner.
			calls := 0
			worker.run(func() { calls++ })
			worker.release()
			reused := pool.acquire()
			if reused != worker {
				reused.stop()
				t.Fatal("pool did not reuse the recovered worker")
			}
			reused.run(func() { calls++ })
			if calls != 2 {
				t.Fatalf("successful calls after panic: got %d, want 2", calls)
			}
		})
	}
}

func BenchmarkFFmpegNativeWorkerRun(b *testing.B) {
	pool := ffiNativeWorkerPool{idle: make(chan *ffiNativeWorker, 1)}
	worker := pool.acquire()
	defer worker.stop()
	call := func() {}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		worker.run(call)
	}
}

func TestFFmpegNativeWorkersRemainIndependentAndBoundIdleThreads(t *testing.T) {
	pool := ffiNativeWorkerPool{idle: make(chan *ffiNativeWorker, 2)}
	first, second, third := pool.acquire(), pool.acquire(), pool.acquire()
	entered, unblock, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() { first.run(func() { close(entered); <-unblock }); close(finished) }()
	<-entered
	other := make(chan struct{})
	go func() { second.run(func() {}); close(other) }()
	select {
	case <-other:
	case <-time.After(time.Second):
		close(unblock)
		<-finished
		t.Fatal("one blocked decoder stalled an independent worker")
	}
	close(unblock)
	<-finished
	first.release()
	second.release()
	third.release()
	select {
	case <-third.stopped:
	default:
		t.Fatal("excess idle worker did not stop")
	}
	a, b := pool.acquire(), pool.acquire()
	defer a.stop()
	defer b.stop()
	if a != first || b != second {
		t.Fatal("idle native threads were not reused")
	}
	// Completion must publish the result, and a reused thread must accept new work.
	value := 0
	a.run(func() { value = 42 })
	if value != 42 {
		t.Fatalf("worker returned before publishing result: %d", value)
	}
	b.run(func() { value++ })
	if value != 43 {
		t.Fatal("second reused worker did not execute")
	}
}
