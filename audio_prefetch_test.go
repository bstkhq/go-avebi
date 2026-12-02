//go:build amd64 || arm64

package avebi

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"
)

func TestAudioPrefetchPreservesPCMAndTail(t *testing.T) {
	for _, rate := range []int{44100, 44103, 48000} {
		pcm := make([]byte, rate*4+28)
		for i := range pcm {
			pcm[i] = byte(i * 31)
		}
		r := newPrefetchAudioReader(bytes.NewReader(pcm), rate)
		defer r.cancel()
		if len(r.buffer)%4 != 0 {
			t.Fatalf("%d Hz: queue capacity splits a stereo PCM16 frame", rate)
		}
		var got []byte
		for _, size := range []int{4, 28, 1024, 8192, 38400} {
			buffer := make([]byte, size)
			n, err := r.Read(buffer)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, buffer[:n]...)
		}
		tail, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, tail...)
		if !bytes.Equal(got, pcm) {
			t.Fatalf("%d Hz: got %d bytes, want %d unchanged PCM bytes", rate, len(got), len(pcm))
		}
		<-r.done
	}
}

type heldAudioSource struct {
	entered chan struct{}
	release chan struct{}
}

func (s *heldAudioSource) Read([]byte) (int, error) {
	close(s.entered)
	<-s.release
	return 0, io.EOF
}

func TestAudioPrefetchCancelUnblocksOutputBeforeDecoder(t *testing.T) {
	s := &heldAudioSource{entered: make(chan struct{}), release: make(chan struct{})}
	r := newPrefetchAudioReader(s, 48000)
	<-s.entered
	read := make(chan error, 1)
	go func() { _, err := r.Read(make([]byte, 4096)); read <- err }()
	r.cancel()
	select {
	case err := <-read:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("cancelled reader: %v", err)
		}
	case <-time.After(time.Second):
		close(s.release)
		t.Fatal("output waited for the blocked decoder")
	}
	close(s.release)
	select {
	case <-r.done:
	case <-time.After(time.Second):
		t.Fatal("producer did not terminate after the decoder returned")
	}
}

func TestAudioPrefetchBoundsQueueAndRetiresBufferedData(t *testing.T) {
	r := newPrefetchAudioReader(bytes.NewReader(make([]byte, 48000*4*10)), 48000)
	defer r.cancel()
	deadline := time.Now().Add(time.Second)
	for {
		r.mu.Lock()
		full := r.size == len(r.buffer)
		capacity := len(r.buffer)
		r.mu.Unlock()
		if capacity > 48000*4/5 {
			t.Fatalf("prefetch exceeds 200 ms: %d bytes", capacity)
		}
		if full {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queue did not fill")
		}
		time.Sleep(time.Millisecond)
	}
	r.cancel()
	if n, err := r.Read(make([]byte, 4096)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("retired output returned buffered PCM: %d, %v", n, err)
	}
	<-r.done
}
