//go:build amd64 || arm64

package avebi

import (
	"errors"
	"os"
)

// Snapshot the descriptor's materialized identity. In particular, Windows
// os.Stat(path) may defer its file ID lookup until a later SameFile call.
func openDefaultAudioSource(path string) (*os.File, os.FileInfo, error) {
	f, err := openDefaultAudioFile(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errors.New("avebi: default audio probe requires a regular local file")
	}
	return f, info, nil
}
