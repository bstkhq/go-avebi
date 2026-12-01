//go:build amd64 || arm64

package avebi

import (
	"testing"
	"time"
)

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
