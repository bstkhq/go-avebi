//go:build !windows && (amd64 || arm64)

package avebi

import (
	"context"
	"errors"
	"fmt"
	"github.com/erparts/go-avebi/internal/testmedia"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestSilentFIFOOpenUsesTheFirstProducer(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg executable required")
	}
	directory := t.TempDir()
	media := filepath.Join(directory, "input.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=s=160x90:r=10:d=1",
		"-c:v", "libx264", "-preset", "ultrafast", "-movflags", "empty_moov+frag_keyframe+default_base_moof", media)
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v\n%s", err, out)
	}
	data, err := os.ReadFile(media)
	if err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(directory, "stream.mp4")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	writerDone := make(chan error, 1)
	go func() {
		writer, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err == nil {
			var n int
			n, err = writer.Write(data)
			if err == nil && n != len(data) {
				err = fmt.Errorf("producer wrote %d/%d bytes", n, len(data))
			}
			_ = writer.Close()
		}
		writerDone <- err
	}()
	type result struct {
		player *Player
		err    error
	}
	opened := make(chan result, 1)
	go func() { p, err := NewPlayerWithOptions(fifo, &PlayerOptions{AudioTrack: -1}); opened <- result{p, err} }()
	select {
	case outcome := <-opened:
		if outcome.err != nil {
			t.Fatal(outcome.err)
		}
		defer outcome.player.Close()
		if err := <-writerDone; err != nil {
			t.Fatalf("first producer failed: %v", err)
		}
		if outcome.player.HasAudio() {
			t.Fatal("silent FIFO opened audio")
		}
	case <-time.After(5 * time.Second):
		// Unblock a broken constructor so the failing regression leaves no
		// writer/reader goroutine behind. This second producer is never part
		// of a passing run.
		rescue, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err == nil {
			_, _ = rescue.Write(data)
			_ = rescue.Close()
		}
		select {
		case outcome := <-opened:
			if outcome.player != nil {
				_ = outcome.player.Close()
			}
		case <-time.After(time.Second):
		}
		t.Fatal("silent constructor needed a second FIFO producer")
	}
}

// A rename must not redirect default selection to a different container. The
// original native handle remains valid; there is no reason to reopen its path.
func TestDefaultAudioUsesOriginalOpenContainer(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "original.mp4")
	replacement := filepath.Join(directory, "replacement.mp4")
	for name, defaultAudio := range map[string]int{path: 2, replacement: 3} {
		if err := testmedia.Multitrack(context.Background(), name, testmedia.Options{Width: 160, Height: 90, Preset: "ultrafast", DefaultAudio: defaultAudio, AudioFirst: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := CreateAudioContextForMedia(path); err != nil && !errors.Is(err, ErrNonNilAudioContext) {
		t.Fatal(err)
	}
	p, err := NewPlayerWithOptions(path, &PlayerOptions{AudioTrack: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.controller.(*ffiLocalController).newAudioPlayer = func(io.Reader) (ffiAudioPlayer, error) { return &fakeFFmpegAudioPlayer{}, nil }
	if err := p.Seek(time.Second); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".open"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	if err := p.SelectAudioTrack(0); err != nil {
		t.Fatal(err)
	}
	if p.SelectedAudioTrack() != 2 {
		t.Fatalf("selected replacement's default: %d", p.SelectedAudioTrack())
	}
	position, err := p.Position()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := p.SelectAudioTrack(0); err != nil {
		t.Fatal(err)
	}
	after, err := p.Position()
	if err != nil {
		t.Fatal(err)
	}
	if after != position {
		t.Fatalf("same default moved position: %s -> %s", position, after)
	}
}
