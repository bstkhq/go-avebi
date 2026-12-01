//go:build amd64 || arm64

package avebi

import (
	"context"
	"errors"
	"fmt"
	"github.com/bstkhq/go-ffmpeg-ffi"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

type synchronousAudioPlayer struct {
	fakeFFmpegAudioPlayer
	source  io.Reader
	readErr error
}

func (p *synchronousAudioPlayer) Play() {
	p.playing = true
	_, p.readErr = p.source.Read(make([]byte, 4))
}

func TestAudioSelectionAllowsSynchronousDeviceRead(t *testing.T) {
	d := &selectableFakeDecoder{fakeMediaDecoder: fakeMediaDecoder{info: backendMediaInfo{AudioIndex: -1, AudioTracks: []AudioTrack{{StreamIndex: 1}}}}}
	c := newFFmpegLocalController(d)
	c.state = Playing
	var output *synchronousAudioPlayer
	c.newAudioPlayer = func(r io.Reader) (ffiAudioPlayer, error) {
		output = &synchronousAudioPlayer{source: r}
		return output, nil
	}
	done := make(chan error, 1)
	go func() { _, err := c.selectAudioTrack(1, 48000); done <- err }()
	select {
	case err := <-done:
		if err != nil || output.readErr != nil {
			t.Fatalf("select=%v read=%v", err, output.readErr)
		}
	case <-time.After(time.Second):
		t.Fatal("selection blocked in the device's synchronous read")
	}
	_ = c.Close()
}

func TestRetiredAudioReaderCannotConsumeNewTimeline(t *testing.T) {
	for _, next := range []int{-1, 2} {
		d := &selectableFakeDecoder{fakeMediaDecoder: fakeMediaDecoder{info: backendMediaInfo{AudioIndex: 1, Audio: &backendAudioInfo{SampleRate: 48000}, AudioTracks: []AudioTrack{{StreamIndex: 1}, {StreamIndex: 2}}}}}
		c := newFFmpegLocalController(d)
		var readers []io.Reader
		c.newAudioPlayer = func(r io.Reader) (ffiAudioPlayer, error) {
			readers = append(readers, r)
			return &fakeFFmpegAudioPlayer{}, nil
		}
		if err := c.Play(); err != nil {
			t.Fatal(err)
		}
		old := readers[0]
		// Hold a dispatched read before it enters the state/decoder critical section.
		c.readMutex.Lock()
		done := make(chan audioReadResult, 1)
		go func() { n, err := old.Read(make([]byte, 4096)); done <- audioReadResult{n, err} }()
		if _, err := c.selectAudioTrack(next, 48000); err != nil {
			t.Fatal(err)
		}
		before := d.readIndex
		c.readMutex.Unlock()
		select {
		case r := <-done:
			if r.n != 0 || !errors.Is(r.err, io.EOF) || d.readIndex != before || len(c.videoQueue) != 0 {
				t.Fatalf("retired reader touched timeline: %+v reads %d -> %d", r, before, d.readIndex)
			}
		case <-time.After(time.Second):
			t.Fatal("retired reader did not terminate")
		}
		_ = c.Close()
	}
}

func shortAudioFixture(t *testing.T) string {
	t.Helper()
	if path := os.Getenv("AVEBI_SHORT_AUDIO_MEDIA"); path != "" {
		return path
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg executable required")
	}
	path := filepath.Join(t.TempDir(), "short-audio.mp4")
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=s=160x90:r=10:d=6", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6", "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=1", "-map", "0:v", "-map", "1:a", "-map", "2:a", "-c:v", "libx264", "-preset", "ultrafast", "-g", "10", "-pix_fmt", "yuv420p", "-c:a", "aac", path}
	cmd := exec.Command("ffmpeg", args...)
	// The fixture encoder uses the system runtime, not decoder-only CI libraries.
	cmd.Env = append([]string{}, os.Environ()...)
	cmd.Env = append(cmd.Env, "LD_LIBRARY_PATH=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v\n%s", err, out)
	}
	return path
}

func TestShortSelectedAudioKeepsVideoClockAndBoundedQueue(t *testing.T) {
	d, err := openFFmpegDecoder(context.Background(), shortAudioFixture(t), backendOpenOptions{OutputSampleRate: 48000})
	if err != nil {
		t.Fatal(err)
	}
	c := newFFmpegLocalController(d)
	defer c.Close()
	var source io.Reader
	output := &fakeFFmpegAudioPlayer{}
	c.newAudioPlayer = func(r io.Reader) (ffiAudioPlayer, error) { source = r; return output, nil }
	c.state = Paused
	c.staticPosition = 3 * time.Second
	if _, err := c.selectAudioTrack(2, 48000); err != nil {
		t.Fatal(err)
	}
	if err := c.Play(); err != nil {
		t.Fatal(err)
	}
	// Model a device consuming PCM at its actual sample rate while rendering.
	var total int64
	var sawMiddle bool
	start := time.Now()
	for time.Since(start) < 5*time.Second {
		n, readErr := source.Read(make([]byte, 1920)) // 10 ms of stereo PCM16
		total += int64(n)
		output.position = time.Duration(total/4) * time.Second / 48000
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				t.Fatal(readErr)
			}
			output.playing = false
		}
		frame, ended, err := c.CurrentVideoFrame()
		if err != nil {
			t.Fatal(err)
		}
		if len(c.videoQueue) > maxAudioReadAheadFrames {
			t.Fatal("unbounded video queue")
		}
		if frame != nil && frame.PTS >= 4*time.Second && frame.PTS < 5*time.Second {
			sawMiddle = true
		}
		if ended {
			if elapsed := time.Since(start); elapsed < 2700*time.Millisecond || !sawMiddle {
				t.Fatalf("premature end after %s, middle=%v", elapsed, sawMiddle)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("video did not finish after its audio track ended")
}

func TestPersistentSubtitleReplacementAndClear(t *testing.T) {
	b := embeddedSubtitleBuilder{pending: -1}
	for _, sub := range []*ffmpeg.Subtitle{
		{PTS: 1000000, Text: "first", EndTime: ffmpeg.SubtitleEndTimeUntilNext},
		{PTS: 2000000, Text: "second", EndTime: ffmpeg.SubtitleEndTimeUntilNext},
		{PTS: 3000000}, // Clear event ends the second cue without adding an empty cue.
		{PTS: 4000000, Text: "finite", EndTime: time.Second},
	} {
		if err := b.add(sub); err != nil {
			t.Fatal(err)
		}
	}
	timeline, err := newSubtitleTimeline(b.cues)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		at   time.Duration
		text string
	}{{1500 * time.Millisecond, "first"}, {2500 * time.Millisecond, "second"}, {3500 * time.Millisecond, ""}, {4500 * time.Millisecond, "finite"}, {5500 * time.Millisecond, ""}} {
		got := timeline.at(tc.at)
		if tc.text == "" {
			if len(got) != 0 {
				t.Fatal(got)
			}
		} else if len(got) != 1 || got[0].Text != tc.text {
			t.Fatalf("at %s: %+v", tc.at, got)
		}
	}
}

func TestShortAudioPublicPlayerPreservesRealTimeVideo(t *testing.T) {
	if os.Getenv("AVEBI_TEST_AUDIO") != "1" {
		t.Skip("requires realtime audio sink")
	}
	path := shortAudioFixture(t)
	if err := CreateAudioContextForMedia(path); err != nil && !errors.Is(err, ErrNonNilAudioContext) {
		t.Fatal(err)
	}
	p, err := NewPlayer(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Seek(3 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := p.Play(); err != nil {
		t.Fatal(err)
	}
	if err := p.SelectAudioTrack(2); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	middle := false
	for time.Since(start) < 6*time.Second {
		if _, err := p.CurrentFrame(); err != nil {
			t.Fatal(err)
		}
		pts := p.LastPresentationOffset()
		if pts >= 4*time.Second && pts < 5*time.Second {
			middle = true
		}
		if p.HasEnded() {
			if time.Since(start) < 2700*time.Millisecond || !middle {
				t.Fatalf("video skipped tail: elapsed=%s middle=%v", time.Since(start), middle)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("short-audio playback did not reach natural EOF")
}

func TestDrainedAudioTailPauseDoesNotAdvanceClock(t *testing.T) {
	c := newFFmpegLocalController(&fakeMediaDecoder{info: backendMediaInfo{Duration: 6 * time.Second, Audio: &backendAudioInfo{SampleRate: 48000}}})
	c.state = Playing
	c.waitingForAudioPTS = false
	c.audioEOF = true
	c.audioPlayer = &fakeFFmpegAudioPlayer{position: time.Second}
	if _, err := c.Position(); err != nil {
		t.Fatal(err)
	}
	if err := c.Pause(); err != nil {
		t.Fatal(err)
	}
	paused := c.staticPosition
	c.referenceTime = time.Now().Add(-time.Hour)
	if err := c.Play(); err != nil {
		t.Fatal(err)
	}
	position, err := c.Position()
	if err != nil || position < paused || position > paused+100*time.Millisecond {
		t.Fatalf("paused tail jumped: %s -> %s (%v)", paused, position, err)
	}
	_ = c.Close()
}

// Model the synchronous prefill performed by the Windows audio device.
type prefillAudioPlayer struct {
	fakeFFmpegAudioPlayer
	source     io.Reader
	bufferSize int
	readErr    error
}

func (p *prefillAudioPlayer) SetBufferSize(duration time.Duration) {
	p.bufferSize = int(audioFramesForDuration(duration, 48000)) * 4
}

func (p *prefillAudioPlayer) Play() {
	p.playing = true
	_, p.readErr = io.ReadFull(p.source, make([]byte, p.bufferSize))
}

func TestHighFrameRateSilentTailStartsWithSynchronousPrefill(t *testing.T) {
	for _, fps := range []int{120, 240} {
		t.Run(fmt.Sprint(fps), func(t *testing.T) {
			d := &fakeMediaDecoder{info: backendMediaInfo{
				Duration: time.Second,
				Video:    &backendVideoInfo{FrameRateNum: fps, FrameRateDen: 1},
				Audio:    &backendAudioInfo{SampleRate: 48000},
			}}
			for i := 0; i < fps; i++ {
				d.frames = append(d.frames, backendFrame{Kind: backendFrameVideo,
					PTS:      time.Duration(i) * time.Second / time.Duration(fps),
					Duration: time.Second / time.Duration(fps)})
			}
			c := newFFmpegLocalController(d)
			defer c.Close()
			output := &prefillAudioPlayer{}
			c.newAudioPlayer = func(r io.Reader) (ffiAudioPlayer, error) {
				output.source = r
				return output, nil
			}
			done := make(chan error, 1)
			go func() { done <- c.Play() }()
			select {
			case err := <-done:
				if err != nil || output.readErr != nil || output.bufferSize == 0 {
					t.Fatalf("play=%v read=%v buffer=%d", err, output.readErr, output.bufferSize)
				}
				if len(c.videoQueue) > maxAudioReadAheadFrames {
					t.Fatal("startup exceeded video queue bound")
				}
			case <-time.After(time.Second):
				_ = c.Close()
				<-done
				t.Fatal("synchronous prefill blocked before device clock could start")
			}
		})
	}
}
