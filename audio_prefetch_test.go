//go:build amd64 || arm64

package avebi

import (
	"bytes"
	"errors"
	"io"
	"sort"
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

type queuedAudioOutput struct {
	fakeFFmpegAudioPlayer
	source  io.Reader
	pcm     []byte
	readErr error
}

func (p *queuedAudioOutput) Play() {
	p.playing = true
	p.pcm = make([]byte, int(audioFramesForDuration(p.buffer, 48000))*4)
	_, p.readErr = io.ReadFull(p.source, p.pcm)
}

func installQueuedAudioOutput(c *ffiLocalController) *queuedAudioOutput {
	output := &queuedAudioOutput{}
	c.newAudioPlayer = func(source io.Reader) (ffiAudioPlayer, error) {
		reader := newPrefetchAudioReader(source, 48000)
		output.source = reader
		return &prefetchAudioPlayer{ffiAudioPlayer: output, reader: reader}, nil
	}
	return output
}

func TestAudioPrefetchDoesNotReplaceContinuousPCMAtVideoQueueLimit(t *testing.T) {
	d := &fakeMediaDecoder{info: backendMediaInfo{
		Duration: time.Second,
		Video:    &backendVideoInfo{FrameRateNum: 60, FrameRateDen: 1},
		Audio:    &backendAudioInfo{SampleRate: 48000, Channels: 2},
	}}
	for i := 0; i < 60; i++ {
		d.frames = append(d.frames, backendFrame{Kind: backendFrameVideo,
			PTS: time.Duration(i) * time.Second / 60, Duration: time.Second / 60})
	}
	for i := 0; i < 48; i++ {
		d.frames = append(d.frames, backendFrame{Kind: backendFrameAudio,
			PTS: time.Duration(i*1024) * time.Second / 48000,
			Audio: backendAudioFrame{PCM: bytes.Repeat([]byte{0x4D}, 4096),
				SampleRate: 48000, Channels: 2}})
	}
	sort.SliceStable(d.frames, func(i, j int) bool { return d.frames[i].PTS < d.frames[j].PTS })
	c := newFFmpegLocalController(d)
	defer c.Close()
	output := installQueuedAudioOutput(c)
	if err := c.Play(); err != nil || output.readErr != nil {
		t.Fatalf("play=%v, prefill=%v", err, output.readErr)
	}
	got := append([]byte(nil), output.pcm...)
	for i := 0; i < 20; i++ {
		time.Sleep(10 * time.Millisecond)
		output.position += 10 * time.Millisecond
		if _, _, err := c.CurrentVideoFrame(); err != nil {
			t.Fatal(err)
		}
		pcm := make([]byte, 1920)
		if _, err := io.ReadFull(output.source, pcm); err != nil {
			t.Fatal(err)
		}
		got = append(got, pcm...)
	}
	if len(got) != 76800 || !bytes.Equal(got, bytes.Repeat([]byte{0x4D}, 76800)) {
		t.Fatalf("continuous PCM changed: bytes=%d, first silence byte=%d", len(got), bytes.IndexByte(got, 0))
	}
}

func TestAudioPrefetchStartsWhenVideoHorizonIsShorterThanInputBlock(t *testing.T) {
	d := &fakeMediaDecoder{info: backendMediaInfo{
		Duration: time.Second,
		Video:    &backendVideoInfo{FrameRateNum: 1000, FrameRateDen: 1},
		Audio:    &backendAudioInfo{SampleRate: 48000, Channels: 2},
	}}
	for i := 0; i < 1000; i++ {
		d.frames = append(d.frames, backendFrame{Kind: backendFrameVideo,
			PTS: time.Duration(i) * time.Millisecond, Duration: time.Millisecond})
	}
	c := newFFmpegLocalController(d)
	defer c.Close()
	output := installQueuedAudioOutput(c)
	done := make(chan error, 1)
	go func() { done <- c.Play() }()
	select {
	case err := <-done:
		if err != nil || output.readErr != nil || len(output.pcm) == 0 {
			t.Fatalf("play=%v, prefill=%v, bytes=%d", err, output.readErr, len(output.pcm))
		}
	case <-time.After(time.Second):
		_ = c.Close()
		<-done
		t.Fatal("prefetch held the available silence while waiting for the first video tick")
	}
}
