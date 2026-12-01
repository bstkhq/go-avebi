//go:build amd64 || arm64

package avebi

import (
	"testing"
	"time"
)

func TestAppendSubtitlesReusesStorage(t *testing.T) {
	c := newFFmpegLocalController(&fakeMediaDecoder{info: backendMediaInfo{Duration: 3 * time.Second}})
	defer c.Close()
	c.state, c.staticPosition = Paused, time.Second
	timeline, err := newSubtitleTimeline([]SubtitleCue{{Start: 0, End: 2 * time.Second, Text: "one"}, {Start: time.Second, End: 3 * time.Second, Text: "two"}})
	if err != nil {
		t.Fatal(err)
	}
	p := &Player{controller: c, subtitleIndex: -2, subtitles: timeline}
	dst := make([]SubtitleCue, 1, 3)
	dst[0] = SubtitleCue{Text: "prefix"}
	if allocs := testing.AllocsPerRun(100, func() {
		var err error
		dst, err = p.AppendSubtitles(dst[:1])
		if err != nil || len(dst) != 3 || dst[0].Text != "prefix" || dst[1].Text != "one" || dst[2].Text != "two" {
			t.Fatal(dst, err)
		}
	}); allocs != 0 {
		t.Fatalf("allocated %v times per lookup", allocs)
	}
	dst[1].Text = "changed"
	current, err := p.CurrentSubtitles()
	if err != nil || current[0].Text != "one" {
		t.Fatal("caller buffer mutated timeline", err)
	}
	for _, state := range []PlaybackState{Stopped, Paused} {
		c.state = state
		if state == Paused {
			p.subtitleIndex = -1
		}
		result, err := p.AppendSubtitles(dst[:1])
		if err != nil || len(result) != 1 || &result[0] != &dst[0] {
			t.Fatalf("inactive append: %v %v", result, err)
		}
	}
	p.closed = true
	result, err := p.AppendSubtitles(dst[:1])
	if err == nil || len(result) != 1 || &result[0] != &dst[0] {
		t.Fatalf("closed append: %v %v", result, err)
	}
}
