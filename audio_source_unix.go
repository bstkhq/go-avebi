//go:build !windows && (amd64 || arm64)

package avebi

import (
	"os"
	"syscall"
)

func openDefaultAudioFile(path string) (*os.File, error) {
	// A pathname can change to a FIFO between the caller's check and open.
	// Nonblocking open allows the descriptor type check to reject it promptly.
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
