//go:build amd64 || arm64

package avebi

import (
	"context"
	"encoding/binary"
	"errors"
	"github.com/erparts/go-avebi/internal/testmedia"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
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
	path := filepath.Join(t.TempDir(), "multitrack.mp4")
	if err := testmedia.Multitrack(context.Background(), path, testmedia.Options{Width: 160, Height: 90, Preset: "ultrafast"}); err != nil {
		t.Fatal(err)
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
	audioTracks[0].StreamIndex, audioTracks[0].Language = 99, "modified"
	subtitleTracks[0].StreamIndex, subtitleTracks[0].Supported = 0, false
	if p.AudioTracks()[0].StreamIndex != 1 || p.AudioTracks()[0].Language != "spa" || p.SubtitleTracks()[0].StreamIndex != 4 || !p.SubtitleTracks()[0].Supported {
		t.Fatal("catalog shares mutable descriptions")
	}
	for i, want := range []string{"Hola, equipo!", "Hello, team!", "Bon dia, món!"} {
		if err := p.SelectSubtitleTrack(context.Background(), 1+i); err != nil {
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
		if p.SelectedSubtitleTrack() != 1+i {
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
	for _, index := range []int{0, 1, 2, 3, -1, -2, 4, 99} {
		d, err := openFFmpegDecoder(context.Background(), path, backendOpenOptions{AudioTrack: index, OutputSampleRate: 48000})
		if index >= -1 && index <= 3 {
			if err != nil {
				t.Fatal(err)
			}
			info := d.Info()
			_ = d.Close()
			want := index
			if want == 0 {
				want = info.DefaultAudioIndex
			}
			if info.AudioIndex != want || (info.Audio == nil) != (index == -1) || len(info.AudioTracks) != 3 {
				t.Fatalf("selection %d: %+v", index, info)
			}
		} else if err == nil {
			_ = d.Close()
			t.Fatalf("accepted %d", index)
		}
	}
	p, err := NewPlayerWithOptions(path, &PlayerOptions{DisableAudio: true, AudioTrack: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.SelectedAudioTrack() != -1 {
		t.Fatal("deprecated DisableAudio did not take precedence")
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
		d := &selectableFakeDecoder{fakeMediaDecoder: fakeMediaDecoder{info: backendMediaInfo{Duration: 3 * time.Second, AudioIndex: 1, Audio: &backendAudioInfo{SampleRate: 44100, Channels: 1}, AudioTracks: []AudioTrack{{StreamIndex: 1}, {StreamIndex: 2}}}}}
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
	d := &selectableFakeDecoder{fakeMediaDecoder: fakeMediaDecoder{info: backendMediaInfo{AudioIndex: -1, AudioTracks: []AudioTrack{{StreamIndex: 1}}}}, selectionError: errors.New("seek failed")}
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
	d := &selectableFakeDecoder{fakeMediaDecoder: fakeMediaDecoder{info: backendMediaInfo{AudioIndex: -1, AudioTracks: []AudioTrack{{StreamIndex: 1}}}}}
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

func TestDefaultAudioIsRestoredAfterExplicitSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "default-second.mp4")
	if err := testmedia.Multitrack(context.Background(), path, testmedia.Options{Width: 160, Height: 90, Preset: "ultrafast", DefaultAudio: 2, AudioFirst: true}); err != nil {
		t.Fatal(err)
	}
	if err := CreateAudioContextForMedia(path); err != nil && !errors.Is(err, ErrNonNilAudioContext) {
		t.Fatal(err)
	}
	for _, initial := range []int{0, 1, -1} {
		p, err := NewPlayerWithOptions(path, &PlayerOptions{AudioTrack: initial})
		if err != nil {
			t.Fatal(err)
		}
		// Selection is paused: exercise the native catalog/default lookup on
		// every platform without requiring a physical audio endpoint.
		p.controller.(*ffiLocalController).newAudioPlayer = func(io.Reader) (ffiAudioPlayer, error) {
			return &fakeFFmpegAudioPlayer{}, nil
		}
		if p.AudioTracks()[0].StreamIndex != 0 {
			t.Fatal("fixture did not separate native indices from selectors")
		}
		if initial == 0 && p.SelectedAudioTrack() != 2 {
			t.Fatalf("native default is not the first: got %d", p.SelectedAudioTrack())
		}
		if initial == -1 && p.SelectedAudioTrack() != -1 {
			t.Fatal("audio not disabled")
		}
		for _, next := range []int{1, 3, 0, -1, 0} {
			if err := p.SelectAudioTrack(next); err != nil {
				t.Fatal(err)
			}
			want := next
			if want == 0 {
				want = 2
			}
			if p.SelectedAudioTrack() != want {
				t.Fatalf("select %d returned %d", next, p.SelectedAudioTrack())
			}
		}
		_ = p.Close()
	}
}

func TestDefaultAudioRejectsChangedSilentSource(t *testing.T) {
	original, err := os.ReadFile(multitrackFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"replaced", "modified", "removed", "directory"} {
		t.Run(change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "original.mp4")
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			p, err := NewPlayerWithOptions(path, &PlayerOptions{AudioTrack: -1})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			if err := p.Seek(time.Second); err != nil {
				t.Fatal(err)
			}
			position, err := p.Position()
			if err != nil {
				t.Fatal(err)
			}
			state, err := p.State()
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "replaced":
				replacement := path + ".new"
				if err := os.WriteFile(replacement, original, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(replacement, path); err != nil {
					skipLockedSourceMutation(t, err)
					t.Fatal(err)
				}
			case "modified":
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, info.ModTime().Add(time.Hour), info.ModTime().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.Remove(path); err != nil {
					skipLockedSourceMutation(t, err)
					t.Fatal(err)
				}
				if change == "directory" {
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := p.SelectAudioTrack(0); err == nil {
				t.Fatal("changed source accepted")
			}
			after, err := p.Position()
			if err != nil {
				t.Fatal(err)
			}
			afterState, err := p.State()
			if err != nil {
				t.Fatal(err)
			}
			if p.SelectedAudioTrack() != -1 || after != position || state != afterState {
				t.Fatalf("failed lookup mutated playback: track=%d time=%v state=%v", p.SelectedAudioTrack(), after, afterState)
			}
		})
	}
}

func skipLockedSourceMutation(t *testing.T, err error) {
	t.Helper()
	// FFmpeg opens files without delete sharing on Windows. The OS rejects
	// these mutations before Avebi can observe them; the descriptor-free
	// guard test below covers their rejection on every platform.
	if runtime.GOOS == "windows" && (os.IsPermission(err) || errors.Is(err, syscall.Errno(32))) {
		t.Skipf("Windows protects the open media from replacement/removal: %v", err)
	}
}

func TestDefaultAudioSourceGuardWithoutNativeFileLock(t *testing.T) {
	media, err := os.ReadFile(multitrackFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"unchanged", "replaced", "modified", "removed", "directory"} {
		t.Run(change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "source.mp4")
			if err := os.WriteFile(path, media, 0600); err != nil {
				t.Fatal(err)
			}
			originalFile, original, err := openDefaultAudioSource(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := originalFile.Close(); err != nil {
				t.Fatal(err)
			}
			c := newFFmpegLocalController(&fakeMediaDecoder{info: backendMediaInfo{AudioIndex: -1}})
			c.state, c.staticPosition = Paused, time.Second
			defer c.Close()
			p := &Player{controller: c, defaultAudioSource: path, defaultAudioSourceInfo: original,
				trackInfo: backendMediaInfo{DefaultAudioIndex: -1, AudioTracks: []AudioTrack{{StreamIndex: 1}}}}
			switch change {
			case "unchanged":
			case "replaced":
				// The old file still exists, guaranteeing a distinct identity.
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, media, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, original.ModTime(), original.ModTime()); err != nil {
					t.Fatal(err)
				}
			case "modified":
				if err := os.Chtimes(path, original.ModTime().Add(time.Hour), original.ModTime().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if change == "directory" {
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
			}
			index, err := p.defaultAudioStream()
			if change == "unchanged" {
				if err != nil || index != 1 {
					t.Fatalf("unchanged valid media: index=%d err=%v", index, err)
				}
				return
			}
			if err == nil {
				t.Fatal("changed source accepted")
			}
			switch change {
			case "replaced", "modified":
				if !strings.Contains(err.Error(), "source changed before default audio probe") {
					t.Fatalf("expected source identity rejection, got %v", err)
				}
			case "removed":
				if !os.IsNotExist(err) {
					t.Fatalf("expected missing source, got %v", err)
				}
			case "directory":
				if !strings.Contains(err.Error(), "requires a regular local file") {
					t.Fatalf("expected nonregular source rejection, got %v", err)
				}
			}
			if c.state != Paused || c.staticPosition != time.Second || c.info.AudioIndex != -1 || p.trackInfo.DefaultAudioIndex != -1 {
				t.Fatal("failed guard changed playback/default selection")
			}
		})
	}
}
