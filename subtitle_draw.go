//go:build amd64 || arm64

package avebi

import (
	"bytes"
	"fmt"
	"image"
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

// SubtitleStyle controls optional subtitle presentation. Zero values use Go
// Regular, white text over a translucent black box, and the bottom of the
// visible video (not its letterbox). Bounds is in viewport pixels; FontSize is
// in pixels and may shrink to fit authored lines. Use CurrentSubtitles for a
// custom renderer. ASS positioning, fonts and effects are not retained.
type SubtitleStyle struct {
	Bounds     image.Rectangle
	FontSize   float64
	Color      color.Color
	Background color.Color
}

var subtitleFont = sync.OnceValues(func() (*text.GoTextFaceSource, error) {
	return text.NewGoTextFaceSource(bytes.NewReader(goregular.TTF))
})

// DrawSubtitles overlays current cues without modifying CurrentFrame or the
// media. Call after Draw. Text/ASS formatting is presented as plain text.
func (p *Player) DrawSubtitles(viewport *ebiten.Image, style *SubtitleStyle) error {
	cues, err := p.CurrentSubtitles()
	if err != nil || len(cues) == 0 {
		return err
	}
	var parts []string
	for _, cue := range cues {
		parts = append(parts, cue.Text)
	}
	value := strings.Join(parts, "\n")
	if utf8.RuneCountInString(value) > 4096 {
		return fmt.Errorf("avebi: subtitle too long for default renderer; use CurrentSubtitles")
	}
	font, err := subtitleFont()
	if err != nil {
		return err
	}
	view := viewport.Bounds()
	w, h := p.Resolution()
	scale := math.Min(float64(view.Dx())/float64(w), float64(view.Dy())/float64(h))
	videoW, videoH := int(float64(w)*scale), int(float64(h)*scale)
	x, y := view.Min.X+(view.Dx()-videoW)/2, view.Min.Y+(view.Dy()-videoH)/2
	bounds := image.Rect(x+videoW/20, y+videoH*80/100, x+videoW*19/20, y+videoH*97/100)
	size := float64(videoH) * 28 / 1080
	foreground := color.Color(color.White)
	background := color.Color(color.NRGBA{A: 210})
	if style != nil {
		if style.Bounds != (image.Rectangle{}) {
			bounds = style.Bounds.Intersect(view)
		}
		if style.FontSize != 0 {
			size = style.FontSize
		}
		if style.Color != nil {
			foreground = style.Color
		}
		if style.Background != nil {
			background = style.Background
		}
	}
	if bounds.Empty() || size <= 0 || math.IsNaN(size) || math.IsInf(size, 0) {
		return fmt.Errorf("avebi: invalid subtitle geometry")
	}
	face := &text.GoTextFace{Source: font, Size: size}
	width, height := text.Measure(value, face, size*1.25)
	padding := math.Min(8, float64(min(bounds.Dx(), bounds.Dy()))/10)
	fit := math.Min(1, math.Min((float64(bounds.Dx())-2*padding)/math.Max(width, 1), (float64(bounds.Dy())-2*padding)/math.Max(height, 1)))
	face.Size *= fit
	width, height = text.Measure(value, face, face.Size*1.25)
	left := float64(bounds.Min.X) + (float64(bounds.Dx())-width)/2
	top := float64(bounds.Max.Y) - height - padding
	vector.DrawFilledRect(viewport, float32(left-padding), float32(top-padding), float32(width+2*padding), float32(height+2*padding), background, false)
	options := &text.DrawOptions{}
	options.GeoM.Translate(float64(bounds.Min.X+bounds.Dx()/2), top)
	options.PrimaryAlign = text.AlignCenter
	options.LineSpacing = face.Size * 1.25
	options.ColorScale.ScaleWithColor(foreground)
	text.Draw(viewport, value, face, options)
	return nil
}
