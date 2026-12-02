//go:build amd64 || arm64

package avebi

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"
)

type refillBlockingDecoder struct {
	fakeMediaDecoder
	blocked chan struct{}
	release chan struct{}
}

func (d *refillBlockingDecoder) ReadFrame(ctx context.Context, pool *backendVideoBufferPool) (backendFrame, error) {
	if d.readIndex < len(d.frames) {
		return d.fakeMediaDecoder.ReadFrame(ctx, pool)
	}
	close(d.blocked)
	<-d.release
	return backendFrame{}, io.EOF
}

func TestAudioReadReturnsAvailablePCMBeforeWaitingForMorePackets(t *testing.T) {
	for _, queued := range []bool{false, true} {
		name := "decoded"
		if queued {
			name = "queued"
		}
		t.Run(name, func(t *testing.T) {
			pcm := []byte{1, 2, 3, 4, 5, 6, 7, 8}
			d := &refillBlockingDecoder{
				fakeMediaDecoder: fakeMediaDecoder{info: backendMediaInfo{Audio: &backendAudioInfo{SampleRate: 48000, Channels: 2}}},
				blocked:          make(chan struct{}), release: make(chan struct{}),
			}
			if !queued {
				d.frames = []backendFrame{{Kind: backendFrameAudio, Audio: backendAudioFrame{PCM: pcm}}}
			}
			c := newFFmpegLocalController(d)
			if queued {
				c.audioQueue = append([]byte(nil), pcm...)
				c.waitingForAudioPTS = false
			}
			buffer := make([]byte, 38400)
			done := make(chan audioReadResult, 1)
			go func() { n, err := c.Read(buffer); done <- audioReadResult{n, err} }()
			select {
			case result := <-done:
				close(d.release)
				if result.err != nil || result.n != len(pcm) || !bytes.Equal(buffer[:result.n], pcm) {
					t.Fatalf("Read = %d, %v, PCM %v", result.n, result.err, buffer[:result.n])
				}
			case <-d.blocked:
				close(d.release)
				<-done
				t.Fatal("available PCM was held while waiting for the next packet")
			case <-time.After(time.Second):
				close(d.release)
				<-done
				t.Fatal("audio read did not return available PCM")
			}
		})
	}
}
