//go:build amd64 || arm64

package avebi

import "runtime"

// Native allocators can retain a separate arena for each OS thread. Running
// decoder operations on migrating Go goroutines spreads repeatedly opened media
// across those arenas, even after FFmpeg frees every allocation. Keep each
// decoder on one thread and reuse a bounded number of idle threads across opens.
// This does not change the process's scheduler or allocator configuration.
var ffmpegNativeWorkers = ffiNativeWorkerPool{idle: make(chan *ffiNativeWorker, 2)}

type ffiNativeWorkerPool struct {
	idle chan *ffiNativeWorker
}

// Active decoders never share a worker: a blocked stream cannot stall another
// player. Only idle workers are capped; excess workers exit when released.
type ffiNativeWorker struct {
	pool     *ffiNativeWorkerPool
	calls    chan func()
	returned chan any
	stopped  chan struct{}
}

func (p *ffiNativeWorkerPool) acquire() *ffiNativeWorker {
	select {
	case w := <-p.idle:
		return w
	default:
	}

	w := &ffiNativeWorker{
		pool: p, calls: make(chan func()),
		returned: make(chan any), stopped: make(chan struct{}),
	}
	go func() {
		defer close(w.stopped)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		for f := range w.calls {
			var panicked any
			func() {
				defer func() { panicked = recover() }()
				f()
			}()
			w.returned <- panicked
		}
	}()
	return w
}

// The owner serializes run and release, including waiting for the result. A
// decoder holds its mutex across the call; a subtitle scan owns its own lease.
// Panics propagate to the caller without terminating the reusable worker.
func (w *ffiNativeWorker) run(f func()) {
	w.calls <- f
	if panicked := <-w.returned; panicked != nil {
		panic(panicked)
	}
}

// Native resources must be freed on the worker before returning its lease.
func (w *ffiNativeWorker) release() {
	select {
	case w.pool.idle <- w:
	default:
		w.stop()
	}
}

func (w *ffiNativeWorker) stop() {
	close(w.calls)
	<-w.stopped
}
