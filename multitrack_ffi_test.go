//go:build amd64 || arm64

package avebi

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func multitrackFixture(t *testing.T) string {
	t.Helper()
	// CI builds decoder-only FFmpeg libraries. Generate the fixture before
	// selecting that runtime so the system encoder keeps its own libraries.
	if path := os.Getenv("AVEBI_MULTITRACK_MEDIA"); path != "" {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg executable required for generated multitrack fixture")
	}
	dir := t.TempDir()
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "color=c=blue:s=160x90:r=15:d=3"}
	for i, hz := range []int{440, 880, 1320} {
		rate := 48000
		if i == 0 {
			rate = 44100
		}
		args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:sample_rate=%d:duration=3", hz, rate))
	}
	for i, value := range []string{"Hola, equipo!", "Hello, team!", "Bon dia, món!"} {
		path := filepath.Join(dir, fmt.Sprintf("%d.srt", i))
		if err := os.WriteFile(path, []byte("1\n00:00:00,250 --> 00:00:01,500\n"+value+"\n"+[]string{"Segunda línea", "Second line", "Segona línia"}[i]+"\n\n2\n00:00:02,000 --> 00:00:02,750\nFinal\n"), 0600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-i", path)
	}
	for i := 0; i < 7; i++ {
		args = append(args, "-map", fmt.Sprint(i))
	}
	args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "15", "-c:a", "aac", "-c:s", "mov_text")
	for i, language := range []string{"spa", "eng", "cat"} {
		args = append(args, fmt.Sprintf("-metadata:s:a:%d", i), "language="+language, fmt.Sprintf("-metadata:s:s:%d", i), "language="+language)
	}
	path := filepath.Join(dir, "multitrack.mp4")
	args = append(args, path)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v\n%s", err, out)
	}
	return path
}

func TestMultitrackBackendSelectsActualAudioAndRetainsVideo(t *testing.T) {
	d, err := openFFmpegDecoder(context.Background(), multitrackFixture(t), backendOpenOptions{OutputSampleRate: 48000})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if len(d.info.AudioTracks) != 3 || len(d.info.SubtitleTracks) != 3 {
		t.Fatalf("catalog: %+v", d.info)
	}
	for i, language := range []string{"spa", "eng", "cat"} {
		if d.info.AudioTracks[i].Language != language || d.info.SubtitleTracks[i].Language != language {
			t.Fatalf("language metadata: %+v", d.info)
		}
	}
	native := d.decoder
	var pool backendVideoBufferPool
	for _, index := range []int{2, 3, 1, -1, 3} {
		if err := d.SelectAudioTrack(index, 750*time.Millisecond, 48000); err != nil {
			t.Fatal(err)
		}
		if d.decoder != native {
			t.Fatal("video decoder replaced")
		}
		var pcm []byte
		var tail time.Duration
		videos := 0
		for {
			frame, err := d.ReadFrame(context.Background(), &pool)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if frame.Kind == backendFrameAudio {
				if frame.PTS < 750*time.Millisecond {
					t.Fatalf("pre-switch audio leaked at %s", frame.PTS)
				}
				if frame.Audio.SampleRate != 48000 || frame.Audio.Channels != 2 {
					t.Fatalf("output format: %+v", frame.Audio)
				}
				pcm = append(pcm, frame.Audio.PCM...)
				tail = frame.PTS + frame.Duration
			} else {
				videos++
			}
			recycleBackendFrame(&pool, &frame)
		}
		if videos < 30 {
			t.Fatalf("video tail missing: %d frames", videos)
		}
		if index == -1 {
			if len(pcm) != 0 {
				t.Fatal("disabled audio decoded")
			}
			continue
		}
		crossings := 0
		for i := 4; i < len(pcm); i += 4 {
			prev := int16(binary.LittleEndian.Uint16(pcm[i-4:]))
			sample := int16(binary.LittleEndian.Uint16(pcm[i:]))
			if prev <= 0 && sample > 0 {
				crossings++
			}
		}
		hz := float64(crossings) * 48000 / float64(len(pcm)/4)
		if math.Abs(hz-float64(index*440)) > 20 {
			t.Fatalf("track %d produced %.1f Hz", index, hz)
		}
		if tail < 2900*time.Millisecond {
			t.Fatalf("lost audio tail: %s", tail)
		}
	}
}

func TestEmbeddedSubtitlesUsePlaybackClockAndPreserveSelectionOnError(t *testing.T) {
	p, err := NewPlayerWithOptions(multitrackFixture(t), &PlayerOptions{DisableAudio: true})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	audioTracks := p.AudioTracks()
	subtitleTracks := p.SubtitleTracks()
	audioTracks[0].Index, audioTracks[0].Language = 99, "modified"
	subtitleTracks[0].Index, subtitleTracks[0].Supported = 0, false
	if p.AudioTracks()[0].Index != 1 || p.AudioTracks()[0].Language != "spa" || p.SubtitleTracks()[0].Index != 4 || !p.SubtitleTracks()[0].Supported {
		t.Fatal("catalog shares mutable descriptions")
	}
	for i, want := range []string{"Hola, equipo!", "Hello, team!", "Bon dia, món!"} {
		if err := p.SelectSubtitleTrack(context.Background(), 4+i); err != nil {
			t.Fatal(err)
		}
		if err := p.Seek(time.Second); err != nil {
			t.Fatal(err)
		}
		cues, err := p.CurrentSubtitles()
		if err != nil {
			t.Fatal(err)
		}
		if len(cues) != 1 || cues[0].Text != want+"\n"+[]string{"Segunda línea", "Second line", "Segona línia"}[i] {
			t.Fatalf("track %d cues: %+v", 4+i, cues)
		}
		if err := p.SelectSubtitleTrack(context.Background(), 0); err == nil {
			t.Fatal("video accepted as subtitles")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := p.SelectSubtitleTrack(ctx, 4); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
		if p.SelectedSubtitleTrack() != 4+i {
			t.Fatal("failed selection changed track")
		}
	}
	if err := p.SetSRT(strings.NewReader("00:00:00,000 --> 00:00:02,000\nExternal català")); err != nil {
		t.Fatal(err)
	}
	if p.SelectedSubtitleTrack() != -2 {
		t.Fatal("external SRT selection")
	}
	if err := p.SetSRT(strings.NewReader("broken")); err == nil {
		t.Fatal("malformed SRT accepted")
	}
	cues, err := p.CurrentSubtitles()
	if err != nil || len(cues) != 1 || cues[0].Text != "External català" {
		t.Fatalf("external cues: %+v, %v", cues, err)
	}
	if err := p.Seek(p.Duration()); err != nil {
		t.Fatal(err)
	}
	if cues, _ := p.CurrentSubtitles(); len(cues) != 0 {
		t.Fatal("cues remain at EOF")
	}
	if err := p.Seek(time.Second); err != nil {
		t.Fatal(err)
	}
	if cues, _ := p.CurrentSubtitles(); len(cues) != 1 {
		t.Fatal("cues missing after seek back")
	}
	if err := p.SelectSubtitleTrack(context.Background(), -1); err != nil {
		t.Fatal(err)
	}
	if cues, _ := p.CurrentSubtitles(); len(cues) != 0 {
		t.Fatal("disabled cues remain")
	}
}

func TestInitialAudioSelection(t *testing.T) {
	path := multitrackFixture(t)
	for _, index := range []int{2, -1, 0, 4, 99} {
		d, err := openFFmpegDecoder(context.Background(), path, backendOpenOptions{AudioTrack: &index, OutputSampleRate: 48000})
		if index == 2 || index == -1 {
			if err != nil {
				t.Fatal(err)
			}
			info := d.Info()
			_ = d.Close()
			if info.AudioIndex != index || (info.Audio == nil) != (index == -1) || len(info.AudioTracks) != 3 {
				t.Fatalf("initial selection %d: %+v", index, info)
			}
		} else if err == nil {
			_ = d.Close()
			t.Fatalf("opened invalid audio index %d", index)
		}
	}
	index := -1
	p, err := NewPlayerWithOptions(path, &PlayerOptions{DisableAudio: true, AudioTrack: &index})
	if err == nil {
		_ = p.Close()
		t.Fatal("conflicting initial audio options accepted")
	}
}

type selectableFakeDecoder struct {
	fakeMediaDecoder
	selectionError error
	selections     []int
}

func (d *selectableFakeDecoder) SelectAudioTrack(index int, position time.Duration, _ int) error {
	if d.selectionError != nil {
		return d.selectionError
	}
	d.selections = append(d.selections, index)
	d.info.AudioIndex = index
	if index == -1 {
		d.info.Audio = nil
	} else {
		d.info.Audio = &backendAudioInfo{SampleRate: 48000, Channels: 2}
	}
	d.frames = []backendFrame{{Kind: backendFrameAudio, PTS: position, Audio: backendAudioFrame{PCM: []byte{9, 9, 9, 9}}}, {Kind: backendFrameVideo, PTS: position, Duration: time.Second / 15}}
	d.readIndex = 0
	return nil
}

func TestTrackSwitchPreservesStateAndDiscardsOldAudio(t *testing.T) {
	for _, state := range []PlaybackState{Paused, Playing} {
		d := &selectableFakeDecoder{fakeMediaDecoder: fakeMediaDecoder{info: backendMediaInfo{Duration: 3 * time.Second, AudioIndex: 1, Audio: &backendAudioInfo{SampleRate: 44100, Channels: 1}, AudioTracks: []AudioTrack{{Index: 1}, {Index: 2}}}}}
		c := newFFmpegLocalController(d)
		old := &fakeFFmpegAudioPlayer{position: time.Second, playing: state == Playing}
		c.audioPlayer = old
		c.state = state
		c.staticPosition = time.Second
		c.waitingForAudioPTS = false
		c.audioQueue = []byte{1, 1, 1, 1}
		c.volume = .3
		c.muted = true
		c.looping = true
		c.newAudioPlayer = func(io.Reader) (ffiAudioPlayer, error) { return &fakeFFmpegAudioPlayer{}, nil }
		if _, err := c.selectAudioTrack(99, 48000); err == nil || old.closed {
			t.Fatal("invalid switch disturbed audio")
		}
		if _, err := c.selectAudioTrack(2, 48000); err != nil {
			t.Fatal(err)
		}
		if !old.closed || c.info.AudioIndex != 2 || c.state != state || c.staticPosition != time.Second {
			t.Fatalf("switch state: %+v", c)
		}
		if c.volume != .3 || !c.muted || !c.looping {
			t.Fatal("controls reset")
		}
		out := make([]byte, 4)
		if _, err := c.Read(out); err != nil {
			t.Fatal(err)
		}
		if out[0] != 9 {
			t.Fatalf("stale PCM: %v", out)
		}
		if _, err := c.selectAudioTrack(-1, 48000); err != nil {
			t.Fatal(err)
		}
		if c.HasAudio() {
			t.Fatal("audio not disabled")
		}
		if _, err := c.selectAudioTrack(1, 48000); err != nil {
			t.Fatal(err)
		}
		if !c.HasAudio() {
			t.Fatal("audio not reenabled")
		}
		_ = c.Close()
	}
}

func TestTrackSwitchFailureStopsIndeterminatePlayback(t *testing.T) {
	d := &selectableFakeDecoder{fakeMediaDecoder: fakeMediaDecoder{info: backendMediaInfo{AudioIndex: -1, AudioTracks: []AudioTrack{{Index: 1}}}}, selectionError: errors.New("seek failed")}
	c := newFFmpegLocalController(d)
	c.state = Playing
	if _, err := c.selectAudioTrack(1, 48000); err == nil {
		t.Fatal("seek failure hidden")
	}
	if c.state != Stopped || c.Error() == nil || c.info.AudioIndex != -1 {
		t.Fatal("failed seek state")
	}
}

func TestTrackSwitchAudioOutputFailureStopsPlayback(t *testing.T) {
	d := &selectableFakeDecoder{fakeMediaDecoder: fakeMediaDecoder{info: backendMediaInfo{AudioIndex: -1, AudioTracks: []AudioTrack{{Index: 1}}}}}
	c := newFFmpegLocalController(d)
	c.state = Playing
	want := errors.New("audio output unavailable")
	c.newAudioPlayer = func(io.Reader) (ffiAudioPlayer, error) { return nil, want }
	if _, err := c.selectAudioTrack(1, 48000); !errors.Is(err, want) {
		t.Fatalf("output error: %v", err)
	}
	if c.state != Stopped || !errors.Is(c.Error(), want) || c.audioPlayer != nil {
		t.Fatal("output failure left playback running or hid the failure")
	}
	_ = c.Close()
}
