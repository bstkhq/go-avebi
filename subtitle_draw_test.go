//go:build amd64 || arm64

package avebi

import (
	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/text/v2"
	"image"
	"strings"
	"testing"
	"time"
)

func TestSubtitleRendererPreservesCustomFaceAndInputs(t *testing.T) {
	canvas := ebiten.NewImage(320, 180)
	defer canvas.Deallocate()
	view := canvas.SubImage(canvas.Bounds().Inset(10)).(*ebiten.Image)
	source, err := subtitleFont()
	if err != nil {
		t.Fatal(err)
	}
	face := &text.GoTextFace{Source: source, Size: 36}
	cues := []SubtitleCue{{Start: 0, End: time.Second, Text: strings.Repeat("Wide text ", 30)}}
	before := cues[0]
	if err := DrawSubtitles(view, cues, face); err != nil {
		t.Fatal(err)
	}
	if face.Size != 36 || face.Source != source || cues[0] != before {
		t.Fatal("caller-owned input mutated")
	}
	for _, bounds := range []image.Rectangle{image.Rect(0, 0, 320, 180), image.Rect(0, 0, 90, 160)} {
		target := ebiten.NewImage(bounds.Dx(), bounds.Dy())
		if err := DrawSubtitles(target, cues, nil); err != nil {
			t.Fatal(err)
		}
		target.Deallocate()
	}
	if err := DrawSubtitles(nil, cues, nil); err == nil {
		t.Fatal("nil viewport accepted")
	}
	if err := DrawSubtitles(nil, nil, nil); err != nil {
		t.Fatal(err)
	}
}
