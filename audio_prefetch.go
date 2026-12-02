//go:build amd64 || arm64

package avebi

import (
	"io"
	"sync"
	"sync/atomic"
)

// prefetchAudioReader keeps decoder work outside Ebitengine's timeStream.Read
// mutex. That mutex is also acquired by the game thread to sample its audio
// clock. The queue holds at most 200 ms of stereo PCM16 plus one input block.
type prefetchAudioReader struct {
	mu     sync.Mutex
	ready  *sync.Cond
	source io.Reader
	buffer []byte
	head   int
	size   int
	err    error
	closed bool
	done   chan struct{}
	demand atomic.Int32
}

func newPrefetchAudioReader(source io.Reader, sampleRate int) *prefetchAudioReader {
	// Round in complete stereo PCM16 frames, including unusual sample rates.
	capacity := max(1024, sampleRate/5) * 4
	r := &prefetchAudioReader{source: source, buffer: make([]byte, capacity), done: make(chan struct{})}
	r.ready = sync.NewCond(&r.mu)
	go r.fill()
	return r
}

func (r *prefetchAudioReader) fill() {
	defer close(r.done)
	block := make([]byte, 4096)
	for {
		r.mu.Lock()
		for !r.closed && r.size == len(r.buffer) {
			r.ready.Wait()
		}
		if r.closed {
			r.mu.Unlock()
			return
		}
		available := min(len(block), len(r.buffer)-r.size)
		r.mu.Unlock()

		var n int
		var err error
		if source, ok := r.source.(interface {
			readAhead([]byte, func() bool) (int, error)
		}); ok {
			n, err = source.readAhead(block[:available], r.outputWaiting)
		} else {
			n, err = r.source.Read(block[:available])
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return
		}
		tail := (r.head + r.size) % len(r.buffer)
		first := copy(r.buffer[tail:], block[:n])
		copy(r.buffer, block[first:n])
		r.size += n
		if err != nil {
			r.err = err
		}
		r.ready.Broadcast()
		r.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (r *prefetchAudioReader) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.size == 0 && !r.closed && r.err == nil {
		r.demand.Add(1)
		defer r.demand.Add(-1)
	}
	for !r.closed && r.size == 0 && r.err == nil {
		r.ready.Wait()
	}
	if r.closed {
		return 0, io.EOF
	}
	if r.size == 0 {
		return 0, r.err
	}
	// Keep each handoff small as well: Ebitengine samples bytes read and Oto's
	// queued byte count separately, before Oto publishes the newly read block.
	n := min(len(dst), r.size, 4096)
	first := copy(dst[:n], r.buffer[r.head:min(r.head+n, len(r.buffer))])
	copy(dst[first:n], r.buffer[:n-first])
	r.head = (r.head + n) % len(r.buffer)
	r.size -= n
	r.ready.Broadcast()
	return n, nil
}

func (r *prefetchAudioReader) outputWaiting() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	// A woken consumer may not yet have copied a block just published by the
	// producer. Those samples already satisfy demand; do not synthesize more.
	return !r.closed && r.size == 0 && r.demand.Load() > 0
}

// cancel releases the output immediately, including when a decoder read is
// still in flight. The controller's generation check retires that decoder read;
// waiting for it here would deadlock against the controller's playback mutex.
func (r *prefetchAudioReader) cancel() {
	r.mu.Lock()
	r.closed = true
	r.ready.Broadcast()
	r.mu.Unlock()
}

type prefetchAudioPlayer struct {
	ffiAudioPlayer
	reader *prefetchAudioReader
}

func (p *prefetchAudioPlayer) cancelRead() { p.reader.cancel() }

func (p *prefetchAudioPlayer) Close() error {
	p.cancelRead()
	return p.ffiAudioPlayer.Close()
}
