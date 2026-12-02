//go:build amd64 || arm64

package avebi

import (
	"testing"
	"time"
)

func TestFFmpegAudioMasterPresentsFrameAtPTS(t *testing.T) {
	for _, tc := range []struct {
		name           string
		position, want time.Duration
	}{
		{"before next frame", 99 * time.Millisecond, 0},
		{"at next frame", 100 * time.Millisecond, 100 * time.Millisecond},
		{"inside next frame", 125 * time.Millisecond, 100 * time.Millisecond},
		{"variable duration", 350 * time.Millisecond, 200 * time.Millisecond},
		{"next variable boundary", 400 * time.Millisecond, 400 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &ffiLocalController{state: Paused, hasAudio: true, staticPosition: tc.position,
				lastVideo: &backendFrame{Kind: backendFrameVideo, PTS: 0, Duration: 100 * time.Millisecond},
				videoQueue: []backendFrame{
					{Kind: backendFrameVideo, PTS: 100 * time.Millisecond, Duration: 100 * time.Millisecond},
					{Kind: backendFrameVideo, PTS: 200 * time.Millisecond, Duration: 200 * time.Millisecond},
					{Kind: backendFrameVideo, PTS: 400 * time.Millisecond, Duration: 100 * time.Millisecond},
				},
			}
			f, ended, err := c.CurrentVideoFrame()
			if err != nil || ended || f == nil {
				t.Fatalf("frame=%v ended=%v error=%v", f, ended, err)
			}
			if f.PTS != tc.want {
				t.Fatalf("at %s displayed %s, want frame starting %s", tc.position, f.PTS, tc.want)
			}
		})
	}
}
