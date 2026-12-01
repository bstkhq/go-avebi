//go:build amd64 || arm64

package avebi

import (
	"bytes"
	"fmt"
	"image/color"
	"math"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/text/v2"
	"github.com/hajimehoshi/ebiten/v2/vector"
	"golang.org/x/image/font/gofont/goregular"
)

var subtitleFont = sync.OnceValues(func() (*text.GoTextFaceSource, error) {
	return text.NewGoTextFaceSource(bytes.NewReader(goregular.TTF))
})

// DrawSubtitles draws plain-text cues at the bottom of viewport. Pass the
// visible video subimage to exclude letterboxing, or a smaller subimage to place
// captions in a specific area. It does not modify the source video or cues.
// A nil face uses Go Regular at 5% of min(height, width*9/16), shrinking long
// authored lines to fit. A supplied face keeps its font and size and is clipped
// to the viewport if it does not fit; its coverage determines supported scripts.
// DrawSubtitles never mutates the caller's face. ASS layout is not interpreted.
func DrawSubtitles(viewport *ebiten.Image, cues []SubtitleCue, face text.Face) error {
	if len(cues) == 0 {
		return nil
	}
	if viewport == nil || viewport.Bounds().Empty() {
		return fmt.Errorf("avebi: invalid subtitle viewport")
	}
	var parts []string
	for _, cue := range cues {
		parts = append(parts, cue.Text)
	}
	value := strings.Join(parts, "\n")
	if utf8.RuneCountInString(value) > 4096 {
		return fmt.Errorf("avebi: subtitle too long for default renderer; use a custom renderer")
	}
	bounds := viewport.Bounds()
	w, h := float64(bounds.Dx()), float64(bounds.Dy())
	padding := math.Min(8, math.Min(w, h)/10)
	defaultFace := face == nil
	if defaultFace {
		font, err := subtitleFont()
		if err != nil {
			return err
		}
		face = &text.GoTextFace{Source: font, Size: 0.05 * math.Min(h, w*9/16)}
	}
	metrics := face.Metrics()
	lineSpacing := (metrics.HAscent + metrics.HDescent) * 1.25
	if lineSpacing <= 0 || math.IsNaN(lineSpacing) || math.IsInf(lineSpacing, 0) {
		return fmt.Errorf("avebi: invalid subtitle font metrics")
	}
	width, height := text.Measure(value, face, lineSpacing)
	if defaultFace {
		fit := math.Min(1, math.Min((w-2*padding)/math.Max(width, 1), (h-2*padding)/math.Max(height, 1)))
		face.(*text.GoTextFace).Size *= fit
		lineSpacing *= fit
		width, height = text.Measure(value, face, lineSpacing)
	}
	left := float64(bounds.Min.X) + (w-width)/2
	top := float64(bounds.Max.Y) - height - padding
	vector.DrawFilledRect(viewport, float32(left-padding), float32(top-padding), float32(width+2*padding), float32(height+2*padding), color.NRGBA{A: 210}, false)
	options := &text.DrawOptions{}
	options.GeoM.Translate(float64(bounds.Min.X)+w/2, top)
	options.PrimaryAlign = text.AlignCenter
	options.LineSpacing = lineSpacing
	options.ColorScale.ScaleWithColor(color.White)
	text.Draw(viewport, value, face, options)
	return nil
}
