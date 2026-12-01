//go:build !windows && (amd64 || arm64)

package avebi

import (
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
