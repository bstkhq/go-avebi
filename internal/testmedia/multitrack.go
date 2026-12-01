// Package testmedia builds reproducible integration media shared by tests and CI.
package testmedia

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

type Options struct {
	Width, Height int
	Preset        string
	DefaultAudio  int
	AudioFirst    bool
}

// Multitrack builds three seconds of H.264, three distinct audio tones and
// three UTF-8 subtitle tracks, with language tags. It requires the ffmpeg CLI.
func Multitrack(ctx context.Context, path string, options Options) error {
	if options.Width <= 0 {
		options.Width = 1280
	}
	if options.Height <= 0 {
		options.Height = 720
	}
	if options.Preset == "" {
		options.Preset = "veryfast"
	}
	dir, err := os.MkdirTemp("", "avebi-test-media-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", fmt.Sprintf("color=c=blue:s=%dx%d:r=15:d=3", options.Width, options.Height)}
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
			return err
		}
		args = append(args, "-i", path)
	}
	order := []int{0, 1, 2, 3, 4, 5, 6}
	if options.AudioFirst {
		order = []int{1, 4, 0, 2, 5, 3, 6}
	}
	for _, i := range order {
		args = append(args, "-map", fmt.Sprint(i))
	}
	args = append(args, "-c:v", "libx264", "-preset", options.Preset, "-pix_fmt", "yuv420p", "-g", "15", "-c:a", "aac", "-c:s", "mov_text")
	for i, language := range []string{"spa", "eng", "cat"} {
		args = append(args, fmt.Sprintf("-metadata:s:a:%d", i), "language="+language, fmt.Sprintf("-metadata:s:s:%d", i), "language="+language)
	}
	if options.DefaultAudio > 0 {
		for i := 0; i < 3; i++ {
			value := "0"
			if i+1 == options.DefaultAudio {
				value = "default"
			}
			args = append(args, fmt.Sprintf("-disposition:a:%d", i), value)
		}
	}
	args = append(args, path)
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	// The encoder must not inherit a decoder-only FFmpeg test library directory.
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH=")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("fixture: %w: %s", err, out)
	}
	return nil
}
