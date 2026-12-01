//go:build windows && (amd64 || arm64)

package avebi

import "os"

func openDefaultAudioFile(path string) (*os.File, error) { return os.Open(path) }
