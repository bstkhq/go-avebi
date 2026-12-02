//go:build amd64 || arm64

package avebi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/bstkhq/go-ffmpeg-ffi"
	"github.com/bstkhq/go-ffmpeg-ffi/avutil"
)

// SelectedSubtitleTrack returns a 1-based catalog position, -1 if disabled, or
// -2 for an external SRT set with SetSRT. Subtitles are disabled on open.
func (p *Player) SelectedSubtitleTrack() int { return p.subtitleIndex }

// SelectSubtitleTrack loads only the selected text track into a bounded cue
// timeline using a separate demuxer. It never decodes a second copy of the video
// or audio. Loading is synchronous and cancellable; failure preserves selection.
// Selection does not seek or interrupt playback. Use -1 to turn subtitles off,
// or n > 0 for SubtitleTracks()[n-1]. Zero is invalid; subtitles start disabled.
func (p *Player) SelectSubtitleTrack(ctx context.Context, index int) error {
	if p.closed {
		return errors.New("avebi: player is closed")
	}
	if ctx == nil {
		return errors.New("avebi: nil subtitle context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := p.controller.(*ffiLocalController); !ok {
		return ErrTrackSelectionUnavailable
	}
	if index == -1 {
		p.subtitleIndex, p.subtitles = -1, subtitleTimeline{}
		return nil
	}
	if index == p.subtitleIndex {
		return nil
	}
	if index < 1 || index > len(p.trackInfo.SubtitleTracks) || !p.trackInfo.SubtitleTracks[index-1].Supported {
		return fmt.Errorf("avebi: unsupported subtitle track %d", index)
	}
	selected := p.trackInfo.SubtitleTracks[index-1]
	timeline, err := loadEmbeddedSubtitles(ctx, p.source, selected.StreamIndex)
	if err != nil {
		return err
	}
	p.subtitleIndex, p.subtitles = index, timeline
	return nil
}

// SetSRT replaces the selected subtitles with an external SubRip timeline.
// It uses the same media clock as embedded subtitles, including seek and loop.
func (p *Player) SetSRT(reader io.Reader) error {
	if p.closed {
		return errors.New("avebi: player is closed")
	}
	if _, ok := p.controller.(*ffiLocalController); !ok {
		return ErrTrackSelectionUnavailable
	}
	cues, err := ParseSRT(reader)
	if err != nil {
		return err
	}
	timeline, err := newSubtitleTimeline(cues)
	if err != nil {
		return err
	}
	p.subtitleIndex, p.subtitles = -2, timeline
	return nil
}

// CurrentSubtitles returns independent plain-text cues at the audio-master
// playback position. Paused cues stay visible; stopped/ended players show none.
// Callers can draw them with their own typography or use DrawSubtitles.
func (p *Player) CurrentSubtitles() ([]SubtitleCue, error) {
	return p.AppendSubtitles(nil)
}

// AppendSubtitles appends the currently visible cues to dst, preserving its
// existing entries. Appending cues reuses dst's capacity without allocation
// when sufficient. Reading playback position can trigger a loop restart and
// allocate playback resources. Pass dst[:0] to reuse a buffer on each frame.
// Paused cues stay visible; disabled, stopped or ended players append nothing.
// On error dst is returned unchanged. Appended cues do not alias the timeline.
func (p *Player) AppendSubtitles(dst []SubtitleCue) ([]SubtitleCue, error) {
	if p.closed {
		return dst, errors.New("avebi: player is closed")
	}
	if p.subtitleIndex == -1 {
		return dst, nil
	}
	position, err := p.Position()
	if err != nil {
		return dst, err
	}
	state, err := p.State()
	if err != nil {
		return dst, err
	}
	if state == Stopped {
		return dst, nil
	}
	return p.subtitles.appendAt(dst, position), nil
}

func loadEmbeddedSubtitles(ctx context.Context, source string, index int) (subtitleTimeline, error) {
	worker := ffmpegNativeWorkers.acquire()
	defer worker.release()
	var timeline subtitleTimeline
	var err error
	worker.run(func() { timeline, err = loadEmbeddedSubtitlesOnWorker(ctx, source, index) })
	return timeline, err
}

func loadEmbeddedSubtitlesOnWorker(ctx context.Context, source string, index int) (subtitleTimeline, error) {
	d, err := ffmpeg.NewDecoderContext(ctx, source, &ffmpeg.DecoderOptions{Streams: []ffmpeg.MediaType{ffmpeg.MediaTypeSubtitle}})
	if err != nil {
		return subtitleTimeline{}, err
	}
	defer d.Close()
	streams, err := d.Streams()
	if err != nil {
		return subtitleTimeline{}, err
	}
	var decoder *ffmpeg.SubtitleDecoder
	for i := range streams {
		if streams[i].Index == index && streams[i].Type == ffmpeg.MediaTypeSubtitle {
			decoder, err = ffmpeg.NewSubtitleDecoder(&streams[i])
			break
		}
	}
	if err != nil {
		return subtitleTimeline{}, err
	}
	if decoder == nil {
		return subtitleTimeline{}, fmt.Errorf("avebi: subtitle track %d not found", index)
	}
	defer decoder.Close()
	builder := embeddedSubtitleBuilder{pending: -1}
	for {
		packet, err := d.ReadPacketContext(ctx)
		if err != nil {
			return subtitleTimeline{}, err
		}
		if packet == nil {
			break
		}
		if packet.StreamIndex() != index {
			continue
		}
		subtitle, err := decoder.Decode(packet)
		if err != nil {
			return subtitleTimeline{}, err
		}
		if err := builder.add(subtitle); err != nil {
			return subtitleTimeline{}, err
		}
	}
	return newSubtitleTimeline(builder.cues)
}

// A persistent cue ends at the next replacement or clear event, not at the
// numeric UINT32_MAX marker. Keep it open at EOF; playback state hides ended media.
type embeddedSubtitleBuilder struct {
	cues    []SubtitleCue
	bytes   int
	pending int
}

func (b *embeddedSubtitleBuilder) add(subtitle *ffmpeg.Subtitle) error {
	if subtitle == nil || (subtitle.Text == "" && b.pending < 0) {
		return nil
	}
	if subtitle.PTS == avutil.AV_NOPTS_VALUE {
		return errors.New("avebi: subtitle has no timestamp")
	}
	if subtitle.PTS < 0 || subtitle.PTS > math.MaxInt64/int64(time.Microsecond) {
		return errors.New("avebi: subtitle timestamp out of range")
	}
	base := time.Duration(subtitle.PTS) * time.Microsecond
	if subtitle.StartTime < 0 || subtitle.StartTime > time.Duration(math.MaxInt64)-base {
		return errors.New("avebi: subtitle start overflows")
	}
	start := base + subtitle.StartTime
	if b.pending >= 0 {
		previous := &b.cues[b.pending]
		if start < previous.Start {
			return errors.New("avebi: persistent subtitles out of order")
		}
		if start == previous.Start {
			b.bytes -= len(previous.Text)
			b.cues = b.cues[:b.pending]
		} else {
			previous.End = start
		}
		b.pending = -1
	}
	text := subtitlePlainText(subtitle.Text, subtitle.Type == ffmpeg.SubtitleTypeASS)
	if text == "" {
		return nil
	}
	end := time.Duration(math.MaxInt64)
	if subtitle.EndTime != ffmpeg.SubtitleEndTimeUntilNext {
		if subtitle.EndTime > time.Duration(math.MaxInt64)-base {
			return errors.New("avebi: subtitle end overflows")
		}
		end = base + subtitle.EndTime
	} else {
		b.pending = len(b.cues)
	}
	b.bytes += len(text)
	if b.bytes > maxSubtitleBytes || len(b.cues) >= maxSubtitleCues {
		return errors.New("avebi: embedded subtitle limit exceeded")
	}
	b.cues = append(b.cues, SubtitleCue{start, end, text})
	return nil
}
