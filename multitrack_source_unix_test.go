//go:build !windows && (amd64 || arm64)

package avebi

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/erparts/go-avebi/internal/testmedia"
)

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
