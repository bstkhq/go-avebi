//go:build linux && (amd64 || arm64)

package avebi

import (
	"runtime"
	"syscall"
	"testing"
)

func TestFFmpegNativeWorkerPreservesOSThreadAcrossReuse(t *testing.T) {
	pool := ffiNativeWorkerPool{idle: make(chan *ffiNativeWorker, 1)}
	var want int
	for activation := 0; activation < 10; activation++ {
		worker := pool.acquire()
		for call := 0; call < 20; call++ {
			var tid int
			worker.run(func() {
				tid = syscall.Gettid()
				runtime.Gosched()
				if syscall.Gettid() != tid {
					tid = -1
				}
			})
			if want == 0 {
				want = tid
			}
			if tid <= 0 || tid != want {
				worker.stop()
				t.Fatalf("native thread changed across calls/opens: got %d, want %d", tid, want)
			}
		}
		worker.release()
	}
	pool.acquire().stop()
}
