//go:build !windows && (amd64 || arm64)

package avebi

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestDefaultAudioSourceRejectsFIFOWithoutWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "changed.mp4")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		f, _, err := openDefaultAudioSource(path)
		if f != nil {
			_ = f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO accepted")
		}
	case <-time.After(time.Second):
		t.Fatal("opening FIFO waited for a writer")
	}
}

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
