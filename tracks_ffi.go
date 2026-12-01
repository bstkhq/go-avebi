//go:build amd64 || arm64

package avebi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/bstkhq/go-ffmpeg-ffi"
	"github.com/hajimehoshi/ebiten/v2/audio"
)

var ErrTrackSelectionUnavailable = errors.New("avebi: track selection requires a local seekable player")

// AudioTrack describes a container stream, without exposing native resources.
// Select tracks by their 1-based position in AudioTracks, not StreamIndex.
type AudioTrack struct {
	StreamIndex int
	Language    string
	Title       string
	Codec       string
	SampleRate  int
	Channels    int
}

// SubtitleTrack describes an embedded subtitle stream. Supported is true for
// MP4 mov_text, SubRip and ASS/SSA text; bitmap subtitles are not rendered.
type SubtitleTrack struct {
	StreamIndex int
	Language    string
	Title       string
	Codec       string
	Supported   bool
}

func tracksFromFFmpeg(d *ffmpeg.Decoder) ([]AudioTrack, []SubtitleTrack, error) {
	streams, err := d.Streams()
	if err != nil {
		return nil, nil, err
	}
	var audioTracks []AudioTrack
	var subtitles []SubtitleTrack
	for _, s := range streams {
		if s.Type != ffmpeg.MediaTypeAudio && s.Type != ffmpeg.MediaTypeSubtitle {
			continue
		}
		metadata := d.GetStreamMetadata(s.Index)
		if s.Type == ffmpeg.MediaTypeAudio {
			audioTracks = append(audioTracks, AudioTrack{s.Index, metadata["language"], metadata["title"], s.CodecName, s.SampleRate, s.Channels})
		} else {
			supported := s.CodecName == "mov_text" || s.CodecName == "subrip" || s.CodecName == "ass" || s.CodecName == "ssa" || s.CodecName == "text"
			subtitles = append(subtitles, SubtitleTrack{s.Index, metadata["language"], metadata["title"], s.CodecName, supported})
		}
	}
	return audioTracks, subtitles, nil
}

// AudioTracks returns independent descriptions of all container audio tracks.
func (p *Player) AudioTracks() []AudioTrack {
	return append([]AudioTrack(nil), p.trackInfo.AudioTracks...)
}

// SubtitleTracks returns independent descriptions of embedded subtitle tracks.
func (p *Player) SubtitleTracks() []SubtitleTrack {
	return append([]SubtitleTrack(nil), p.trackInfo.SubtitleTracks...)
}

// SelectedAudioTrack returns the 1-based catalog position, or -1 for no audio.
func (p *Player) SelectedAudioTrack() int {
	c, ok := p.controller.(*ffiLocalController)
	if !ok {
		return -1
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	for i, track := range c.info.AudioTracks {
		if track.StreamIndex == c.info.AudioIndex {
			return i + 1
		}
	}
	return -1
}

// SelectAudioTrack switches at the current position, preserving pause/play,
// volume, mute and looping. -1 disables audio, 0 restores FFmpeg's default,
// and n > 0 selects AudioTracks()[n-1]. The video decoder is retained.
// Call Player methods on the Ebitengine thread, as with Seek and CurrentFrame.
// Invalid indices and incompatible audio contexts leave playback unchanged.
// A native seek failure stops playback because its position is indeterminate.
func (p *Player) SelectAudioTrack(index int) error {
	if p.closed {
		return errors.New("avebi: player is closed")
	}
	c, ok := p.controller.(*ffiLocalController)
	if !ok {
		return ErrTrackSelectionUnavailable
	}
	if index < -1 || index > len(p.trackInfo.AudioTracks) {
		return fmt.Errorf("avebi: invalid audio track %d", index)
	}
	streamIndex := -1
	if index == 0 {
		var err error
		streamIndex, err = p.defaultAudioStream()
		if err != nil {
			return err
		}
	} else if index > 0 {
		streamIndex = p.trackInfo.AudioTracks[index-1].StreamIndex
	}
	rate := 0
	if streamIndex >= 0 {
		var track *AudioTrack
		for i := range p.trackInfo.AudioTracks {
			if p.trackInfo.AudioTracks[i].StreamIndex == streamIndex {
				track = &p.trackInfo.AudioTracks[i]
				break
			}
		}
		if track == nil {
			return fmt.Errorf("avebi: default audio stream %d is missing", streamIndex)
		}
		ctx := audio.CurrentContext()
		if ctx == nil {
			return ErrNilAudioContext
		}
		rate = ctx.SampleRate()
		if err := checkSampleRateMismatch(backendMediaInfo{Audio: &backendAudioInfo{SampleRate: track.SampleRate}}, rate, &PlayerOptions{RejectSampleRateMismatch: p.rejectSampleRateMismatch}); err != nil {
			return err
		}
	}
	frame, err := c.selectAudioTrack(streamIndex, rate)
	if err != nil {
		return err
	}
	if frame != nil {
		if err := p.copyFrame(frame); err != nil {
			return err
		}
		p.currentPresOffset = frame.PTS
	}
	return nil
}

// Initially silent opens do not select or open an audio codec, or seek the
// source. Resolve the default lazily only if a local caller later requests it.
func (p *Player) defaultAudioStream() (int, error) {
	if p.trackInfo.DefaultAudioIndex >= 0 || len(p.trackInfo.AudioTracks) == 0 {
		return p.trackInfo.DefaultAudioIndex, nil
	}
	if p.defaultAudioSourceInfo == nil {
		return -1, errors.New("avebi: resolving default audio after a silent open requires an unchanged regular local file")
	}
	current, err := os.Stat(p.defaultAudioSource)
	if err != nil {
		return -1, err
	}
	if !sameDefaultAudioSource(p.defaultAudioSourceInfo, current) {
		return -1, errors.New("avebi: source changed since the silent open")
	}
	file, err := os.Open(p.defaultAudioSource)
	if err != nil {
		return -1, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return -1, err
	}
	if !sameDefaultAudioSource(p.defaultAudioSourceInfo, opened) {
		return -1, errors.New("avebi: source changed before default audio probe")
	}
	// Probe the verified descriptor, not its pathname, so a later rename cannot
	// redirect the demuxer. No playback codec is opened by this query.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d, err := ffmpeg.NewDecoderFromReaderContext(ctx, file, &ffmpeg.DecoderOptions{Streams: []ffmpeg.MediaType{ffmpeg.MediaTypeAudio}})
	if err != nil {
		return -1, err
	}
	defer d.Close()
	current, err = file.Stat()
	if err != nil {
		return -1, err
	}
	if !sameDefaultAudioSource(p.defaultAudioSourceInfo, current) {
		return -1, errors.New("avebi: source changed during default audio probe")
	}
	if stream := d.AudioStream(); stream != nil {
		p.trackInfo.DefaultAudioIndex = stream.Index
	}
	return p.trackInfo.DefaultAudioIndex, nil
}

func sameDefaultAudioSource(original, current os.FileInfo) bool {
	return current.Mode().IsRegular() && os.SameFile(original, current) &&
		original.Size() == current.Size() && original.ModTime().Equal(current.ModTime())
}

type audioTrackSelector interface {
	SelectAudioTrack(index int, position time.Duration, sampleRate int) error
}

func (c *ffiLocalController) selectAudioTrack(index, sampleRate int) (*backendFrame, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.closed {
		return nil, errors.New("avebi: player is closed")
	}
	selector, ok := c.decoder.(audioTrackSelector)
	if !ok {
		return nil, ErrTrackSelectionUnavailable
	}
	valid := index == -1
	for _, track := range c.info.AudioTracks {
		valid = valid || track.StreamIndex == index
	}
	if !valid {
		return nil, fmt.Errorf("avebi: invalid audio track %d", index)
	}
	if index == c.info.AudioIndex {
		return c.lastVideo, nil
	}
	position, err := c.noLockPosition(time.Now())
	if err != nil {
		return nil, err
	}
	previousState := c.state
	c.decodeGeneration++
	if err := c.noLockCloseAudioPlayer(); err != nil {
		return nil, err
	}
	c.decoderMutex.Lock()
	err = selector.SelectAudioTrack(index, position, sampleRate)
	if err == nil {
		c.info = c.decoder.Info()
	}
	c.decoderMutex.Unlock()
	if err != nil {
		c.noLockResetPlayback(position)
		c.state, c.decodeErr = Stopped, err
		return nil, err
	}
	c.hasAudio = c.info.Audio != nil
	c.audioSampleRate = sampleRate
	c.noLockResetPlayback(position)
	frame, err := c.noLockFinishSeek(position, previousState, true)
	if err != nil {
		c.state, c.decodeErr = Stopped, err
	}
	return frame, err
}

func (d *ffiDecoder) SelectAudioTrack(index int, position time.Duration, sampleRate int) error {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	if d.closed {
		return errors.New("avebi: FFmpeg decoder is closed")
	}
	if err := d.decoder.SelectAudioStream(index, position); err != nil {
		return err
	}
	info := mediaInfoFromFFmpeg(d.decoder)
	d.info.Audio, d.info.AudioIndex = info.Audio, info.AudioIndex
	if sampleRate > 0 {
		d.outputSampleRate = sampleRate
	}
	d.resetSeekLocked(position)
	return nil
}
