//go:build amd64 || arm64

package avebi

import (
	"context"
	"errors"
	"io"
	"math"
	"sync"
	"time"

	"github.com/hajimehoshi/ebiten/v2/audio"
)

const ffiPlayerBufferSize = 200 * time.Millisecond

// Bound decoded video retained by audio reads, including silent audio tails.
const maxAudioReadAheadFrames = 16

type ffiAudioPlayer interface {
	Play()
	Pause()
	IsPlaying() bool
	Position() time.Duration
	SetBufferSize(time.Duration)
	SetVolume(float64)
	Close() error
}

type ffiAudioPlayerFactory func(io.Reader) (ffiAudioPlayer, error)

type playbackController interface {
	State() (PlaybackState, error)
	Play() error
	Pause() error
	Stop() error
	Close() error
	Seek(time.Duration) (*backendFrame, error)
	Position() (time.Duration, error)
	Duration() time.Duration
	SetLooping(bool)
	GetLooping() bool
	HasEnded() bool
	HasAudio() bool
	GetVolume() float64
	SetVolume(float64)
	GetMuted() bool
	SetMuted(bool)
	CurrentVideoFrame() (*backendFrame, bool, error)
	Error() error
}

var _ playbackController = (*ffiLocalController)(nil)

type ffiLocalController struct {
	// mutex protects playback state. Native decoder calls are serialized
	// separately so an audio read cannot hold playback state while decoding.
	mutex        sync.Mutex
	readMutex    sync.Mutex
	decoderMutex sync.Mutex
	decoder      mediaDecoder
	info         backendMediaInfo

	state   PlaybackState
	looping bool
	ended   bool
	closed  bool

	referenceTime     time.Time
	referencePosition time.Duration
	staticPosition    time.Duration

	lastVideo             *backendFrame
	videoQueue            []backendFrame
	videoBuffers          backendVideoBufferPool
	audioQueue            []byte
	audioReady            *sync.Cond
	audioReadBytes        int64
	audioGapFrames        int64
	audioNeedsAlignment   bool
	audioSampleRate       int
	audioClockFinished    bool
	audioPlaybackTime     time.Time
	audioPlaybackPosition time.Duration

	hasAudio           bool
	audioPlayer        ffiAudioPlayer
	newAudioPlayer     ffiAudioPlayerFactory
	audioEOF           bool
	firstAudioPTS      time.Duration
	waitingForAudioPTS bool
	volume             float64
	muted              bool

	decodeErr error

	// decodeGeneration invalidates a frame decoded across a seek, reset, or
	// close while the playback mutex was released.
	decodeGeneration uint64
}

func newFFmpegLocalController(decoder mediaDecoder) *ffiLocalController {
	info := decoder.Info()
	c := &ffiLocalController{
		decoder:             decoder,
		info:                info,
		state:               Stopped,
		hasAudio:            info.Audio != nil,
		newAudioPlayer:      newEbitengineAudioPlayer,
		waitingForAudioPTS:  info.Audio != nil,
		audioNeedsAlignment: true,
		volume:              1,
		videoQueue:          make([]backendFrame, 0, 8),
		audioQueue:          make([]byte, 0, 4096),
	}
	c.audioReady = sync.NewCond(&c.mutex)
	if info.Audio != nil {
		c.audioSampleRate = info.Audio.SampleRate
	}
	return c
}

func (c *ffiLocalController) State() (PlaybackState, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if _, err := c.noLockPosition(time.Now()); err != nil {
		return invalidPlaybackState, err
	}
	return c.state, nil
}

func (c *ffiLocalController) Play() error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.closed {
		return errors.New("avebi: player is closed")
	}
	if c.state == Playing {
		return nil
	}
	if c.ended {
		if err := c.noLockCloseAudioPlayer(); err != nil {
			return err
		}
		if err := c.seekDecoder(0); err != nil {
			return err
		}
		c.noLockResetPlayback(0)
	}

	if c.hasAudio {
		if c.audioPlayer == nil {
			if err := c.noLockCreateAudioPlayer(); err != nil {
				return err
			}
		}
		c.state = Playing
		if c.audioClockFinished {
			c.referenceTime = time.Now()
			return nil
		}
		c.noLockPlayAudioPlayer()
		return nil
	}

	c.referenceTime = time.Now()
	c.state = Playing
	return nil
}

func (c *ffiLocalController) Pause() error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.state != Playing {
		return nil
	}
	position, err := c.noLockPosition(time.Now())
	if err != nil {
		return err
	}
	if c.ended {
		return nil
	}
	c.staticPosition = position
	c.referencePosition = position
	c.referenceTime = time.Now()
	c.state = Paused
	if c.audioPlayer != nil {
		c.audioPlayer.Pause()
	}
	return nil
}

func (c *ffiLocalController) Stop() error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.closed {
		return nil
	}
	if err := c.noLockCloseAudioPlayer(); err != nil {
		return err
	}
	if err := c.seekDecoder(0); err != nil {
		return err
	}
	c.noLockResetPlayback(0)
	c.state = Stopped
	return nil
}

func (c *ffiLocalController) Close() error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	c.decodeGeneration++
	playerErr := c.noLockCloseAudioPlayer()
	c.noLockRecycleVideoFrames()
	decoderErr := c.closeDecoder()
	c.videoBuffers.clear()
	return errors.Join(playerErr, decoderErr)
}

func (c *ffiLocalController) Seek(position time.Duration) (*backendFrame, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.closed {
		return nil, errors.New("avebi: player is closed")
	}

	position = max(position, 0)
	if c.info.Duration > 0 {
		position = min(position, c.info.Duration)
	}
	previousState := c.state
	if err := c.noLockCloseAudioPlayer(); err != nil {
		return nil, err
	}
	if err := c.seekDecoder(position); err != nil {
		return nil, err
	}
	c.noLockResetPlayback(position)
	return c.noLockFinishSeek(position, previousState, false)
}

func (c *ffiLocalController) noLockFinishSeek(position time.Duration, previousState PlaybackState, keepPosition bool) (*backendFrame, error) {
	if c.info.Duration > 0 && position >= c.info.Duration {
		c.staticPosition = c.info.Duration
		c.referencePosition = c.info.Duration
		c.ended = true
		c.state = Stopped
		return nil, nil
	}

	frame, err := c.noLockPrimeAfterSeek()
	if err != nil {
		return nil, err
	}
	if frame != nil && !keepPosition {
		c.staticPosition = frame.PTS
		c.referencePosition = frame.PTS
	}
	c.referenceTime = time.Now()

	switch previousState {
	case Playing:
		c.state = Playing
		if c.hasAudio {
			if err := c.noLockCreateAudioPlayer(); err != nil {
				return nil, err
			}
			c.noLockPlayAudioPlayer()
		}
	case Paused:
		c.state = Paused
	default:
		if position == 0 {
			c.state = Stopped
		} else {
			c.state = Paused
		}
	}

	return frame, nil
}

// noLockPrimeAfterSeek buffers accepted audio until the first accepted video
// frame. The decoder's Seek contract has already filtered both streams to the
// requested target.
func (c *ffiLocalController) noLockPrimeAfterSeek() (*backendFrame, error) {
	for {
		frame, err := c.readDecoderFrame(context.Background())
		if err != nil {
			if errors.Is(err, io.EOF) {
				return c.lastVideo, nil
			}
			return nil, err
		}
		switch frame.Kind {
		case backendFrameVideo:
			c.noLockReplaceLastVideo(frame)
			return c.lastVideo, nil
		case backendFrameAudio:
			if c.hasAudio {
				c.noLockQueueAudio(frame)
			}
		}
	}
}

func (c *ffiLocalController) Position() (time.Duration, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.noLockPosition(time.Now())
}

func (c *ffiLocalController) noLockPosition(now time.Time) (time.Duration, error) {
	if c.ended {
		return c.info.Duration, nil
	}

	var position time.Duration
	switch {
	case c.state != Playing:
		position = c.staticPosition
	case c.hasAudio && c.audioPlayer != nil && !c.waitingForAudioPTS:
		position = c.firstAudioPTS + c.audioPlayer.Position()
		c.audioPlaybackPosition, c.audioPlaybackTime = position, now
	case c.hasAudio:
		position = c.staticPosition
	default:
		if c.referenceTime.IsZero() {
			c.referenceTime = now
		}
		position = c.referencePosition + now.Sub(c.referenceTime)
	}
	if c.hasAudio && c.audioEOF && c.state == Playing && c.audioPlayer != nil && (c.audioClockFinished || !c.audioPlayer.IsPlaying()) {
		// An exhausted audio track is not necessarily the end of the video.
		// Continue from the drained audio position using elapsed wall time.
		if !c.audioClockFinished {
			c.referencePosition = max(position, c.staticPosition)
			c.referenceTime = now
			c.audioClockFinished = true
		}
		position = c.referencePosition + now.Sub(c.referenceTime)
	}

	if c.info.Duration <= 0 || position < c.info.Duration {
		return max(position, 0), nil
	}
	if c.looping {
		if c.hasAudio {
			if !c.audioEOF {
				return c.info.Duration, nil
			}
			if err := c.noLockCloseAudioPlayer(); err != nil {
				return 0, err
			}
			if err := c.seekDecoder(0); err != nil {
				return 0, err
			}
			c.noLockResetPlayback(0)
			c.state = Playing
			if err := c.noLockCreateAudioPlayer(); err != nil {
				c.state = Stopped
				return 0, err
			}
			c.noLockPlayAudioPlayer()
			return 0, nil
		}
		position %= c.info.Duration
		if err := c.seekDecoder(position); err != nil {
			return 0, err
		}
		c.noLockRecycleVideoFrames()
		c.referencePosition = position
		c.referenceTime = now
		return position, nil
	}

	c.ended = true
	c.state = Stopped
	c.staticPosition = c.info.Duration
	c.referencePosition = c.info.Duration
	if c.audioPlayer != nil {
		c.audioPlayer.Pause()
	}
	return c.info.Duration, nil
}

func (c *ffiLocalController) Duration() time.Duration { return c.info.Duration }

func (c *ffiLocalController) SetLooping(looping bool) {
	c.mutex.Lock()
	c.looping = looping
	c.mutex.Unlock()
}

func (c *ffiLocalController) GetLooping() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.looping
}

func (c *ffiLocalController) HasEnded() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if !c.ended && !c.looping {
		if _, err := c.noLockPosition(time.Now()); err != nil && c.decodeErr == nil {
			c.decodeErr = err
		}
	}
	return c.ended && !c.looping
}

func (c *ffiLocalController) HasAudio() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.hasAudio
}

func (c *ffiLocalController) GetVolume() float64 {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.volume
}

func (c *ffiLocalController) SetVolume(volume float64) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.volume = volume
	if c.audioPlayer != nil {
		c.audioPlayer.SetVolume(c.noLockEffectiveVolume())
	}
}

func (c *ffiLocalController) GetMuted() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.muted
}

func (c *ffiLocalController) SetMuted(muted bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.muted = muted
	if c.audioPlayer != nil {
		c.audioPlayer.SetVolume(c.noLockEffectiveVolume())
	}
}

func (c *ffiLocalController) noLockEffectiveVolume() float64 {
	if c.muted {
		return 0
	}
	return c.volume
}

func (c *ffiLocalController) CurrentVideoFrame() (*backendFrame, bool, error) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.state == Stopped {
		return c.lastVideo, c.ended, nil
	}
	position, err := c.noLockPosition(time.Now())
	if err != nil {
		return nil, false, err
	}

	if c.hasAudio {
		c.noLockConsumeVideoQueue(position)
		return c.lastVideo, c.ended, nil
	}
	if c.ended {
		return c.lastVideo, true, nil
	}

	for c.lastVideo == nil || c.lastVideo.PTS+c.frameDuration() < position {
		frame, err := c.readDecoderFrame(context.Background())
		if err != nil {
			if errors.Is(err, io.EOF) {
				if c.looping {
					if err := c.seekDecoder(0); err != nil {
						return nil, false, err
					}
					c.noLockRecycleVideoFrames()
					c.referencePosition = 0
					c.referenceTime = time.Now()
					return nil, false, nil
				}
				c.ended = true
				c.state = Stopped
				c.staticPosition = c.info.Duration
				c.referencePosition = c.info.Duration
				return c.lastVideo, true, nil
			}
			c.decodeErr = err
			return nil, false, err
		}
		if frame.Kind == backendFrameVideo {
			c.noLockReplaceLastVideo(frame)
		}
	}
	return c.lastVideo, false, nil
}

func (c *ffiLocalController) noLockConsumeVideoQueue(position time.Duration) {
	consumed := 0
	for consumed < len(c.videoQueue) {
		frame := &c.videoQueue[consumed]
		if c.lastVideo != nil && frame.PTS > position {
			break
		}
		next := *frame
		*frame = backendFrame{}
		c.noLockReplaceLastVideo(next)
		consumed++
	}
	if consumed > 0 {
		copy(c.videoQueue, c.videoQueue[consumed:])
		clear(c.videoQueue[len(c.videoQueue)-consumed:])
		c.videoQueue = c.videoQueue[:len(c.videoQueue)-consumed]
		if c.audioReady != nil {
			c.audioReady.Broadcast()
		}
	}
}

func (c *ffiLocalController) noLockReplaceLastVideo(frame backendFrame) {
	recycleBackendFrame(&c.videoBuffers, c.lastVideo)
	copyFrame := frame
	c.lastVideo = &copyFrame
}

func (c *ffiLocalController) noLockRecycleVideoFrames() {
	recycleBackendFrame(&c.videoBuffers, c.lastVideo)
	c.lastVideo = nil
	for i := range c.videoQueue {
		recycleBackendFrame(&c.videoBuffers, &c.videoQueue[i])
	}
	c.videoQueue = c.videoQueue[:0]
}

func (c *ffiLocalController) frameDuration() time.Duration {
	if c.info.Video == nil {
		return 0
	}
	return c.info.Video.FrameDuration()
}

func (c *ffiLocalController) Error() error {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.decodeErr
}

// ffiAudioReader binds an output to the timeline it was created for. A retired
// output must never consume the next output's queue or advance its decoder.
type ffiAudioReader struct {
	controller *ffiLocalController
	generation uint64
}

func (r *ffiAudioReader) Read(buffer []byte) (int, error) {
	return r.controller.readAudio(buffer, r.generation)
}

func (r *ffiAudioReader) readAhead(buffer []byte, outputWaiting func() bool) (int, error) {
	return r.controller.readAudioWithDemand(buffer, r.generation, outputWaiting)
}

func (c *ffiLocalController) Read(buffer []byte) (int, error) {
	c.mutex.Lock()
	generation := c.decodeGeneration
	c.mutex.Unlock()
	return c.readAudio(buffer, generation)
}

func (c *ffiLocalController) readAudio(buffer []byte, generation uint64) (int, error) {
	return c.readAudioWithDemand(buffer, generation, nil)
}

func (c *ffiLocalController) readAudioWithDemand(buffer []byte, generation uint64, outputWaiting func() bool) (int, error) {
	if len(buffer)&3 != 0 {
		buffer = buffer[:len(buffer)&(math.MaxInt-3)]
	}
	c.readMutex.Lock()
	defer c.readMutex.Unlock()

	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.closed || generation != c.decodeGeneration || !c.hasAudio {
		return 0, io.EOF
	}

	served := c.noLockCopyAudio(buffer)
	// The output can request a large prefetch buffer while the audio clock
	// waits for this reader. Return available PCM before decoding more video:
	// io.Reader permits a short read, and the output will refill as needed.
	if served > 0 {
		return served, nil
	}
	buffer = buffer[served:]
	for len(buffer) > 0 {
		if c.closed || generation != c.decodeGeneration || !c.hasAudio {
			return served, io.EOF
		}
		if len(c.videoQueue) >= maxAudioReadAheadFrames && c.state == Playing && !c.audioPlaybackTime.IsZero() {
			// Rendering may be suspended while audio still plays. Retain the
			// latest due frame, but release superseded queued frames. Do not
			// replace lastVideo here: the game thread may be copying it.
			// Never call the output from its reader: synchronous Play can hold
			// the output's own mutex. Extrapolate the last sampled playback
			// clock while rendering is suspended; the game resamples it normally.
			position := c.audioPlaybackPosition + time.Since(c.audioPlaybackTime)
			drop := 0
			for drop+1 < len(c.videoQueue) && c.videoQueue[drop+1].PTS+c.videoQueue[drop+1].Duration <= position {
				recycleBackendFrame(&c.videoBuffers, &c.videoQueue[drop])
				drop++
			}
			if drop > 0 {
				copy(c.videoQueue, c.videoQueue[drop:])
				clear(c.videoQueue[len(c.videoQueue)-drop:])
				c.videoQueue = c.videoQueue[:len(c.videoQueue)-drop]
			}
		}
		if len(c.videoQueue) >= maxAudioReadAheadFrames {
			// Missing/ended audio must not cause an unbounded search through the
			// rest of the video. Supply silence only up to buffered video time.
			// A full video queue limits speculative prefetch; it does not
			// establish an audio gap. Only supply silence when the output
			// actually needs samples, otherwise wait for video consumption.
			if outputWaiting == nil || outputWaiting() {
				last := c.videoQueue[len(c.videoQueue)-1]
				if copied := c.noLockAudioSilence(buffer, last.PTS+last.Duration); copied > 0 {
					return served + copied, nil
				}
			}
			wake := time.AfterFunc(10*time.Millisecond, func() {
				c.mutex.Lock()
				c.audioReady.Broadcast()
				c.mutex.Unlock()
			})
			c.audioReady.Wait()
			wake.Stop()
			continue
		}
		// Reserve the decoder while the generation is still protected. A read
		// dispatched before selection cannot enter the decoder after selection.
		c.decoderMutex.Lock()
		c.mutex.Unlock()
		frame, err := c.decoder.ReadFrame(context.Background(), &c.videoBuffers)
		c.decoderMutex.Unlock()
		c.mutex.Lock()
		if c.closed {
			// Close already cleared the pool; let this final buffer become
			// unreachable instead of retaining it in a closed controller.
			return served, io.EOF
		}
		if generation != c.decodeGeneration {
			recycleBackendFrame(&c.videoBuffers, &frame)
			return served, io.EOF
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				// The decoder can reach EOF while Oto still has buffered PCM to
				// play. The playback clock, not this read-ahead boundary, decides
				// when media ended.
				c.audioEOF = true
				return served, io.EOF
			}
			if c.decodeErr == nil {
				c.decodeErr = err
			}
			c.state = Stopped
			return served, io.EOF
		}

		switch frame.Kind {
		case backendFrameVideo:
			c.videoQueue = append(c.videoQueue, frame)
		case backendFrameAudio:
			c.noLockQueueAudio(frame)
		}

		copied := c.noLockCopyAudio(buffer)
		served += copied
		buffer = buffer[copied:]
		if served > 0 {
			return served, nil
		}
	}
	return served, nil
}

func (c *ffiLocalController) readDecoderFrame(ctx context.Context) (backendFrame, error) {
	c.decoderMutex.Lock()
	defer c.decoderMutex.Unlock()
	return c.decoder.ReadFrame(ctx, &c.videoBuffers)
}

func (c *ffiLocalController) seekDecoder(position time.Duration) error {
	c.decoderMutex.Lock()
	defer c.decoderMutex.Unlock()
	return c.decoder.Seek(position)
}

func (c *ffiLocalController) closeDecoder() error {
	c.decoderMutex.Lock()
	defer c.decoderMutex.Unlock()
	return c.decoder.Close()
}

func (c *ffiLocalController) noLockCopyAudio(buffer []byte) int {
	gap := int(min(int64(len(buffer)/4), c.audioGapFrames)) * 4
	clear(buffer[:gap])
	c.audioGapFrames -= int64(gap / 4)
	buffer = buffer[gap:]
	copied := copy(buffer, c.audioQueue)
	if copied == len(c.audioQueue) {
		c.audioQueue = c.audioQueue[:0]
	} else if copied > 0 {
		remaining := copy(c.audioQueue, c.audioQueue[copied:])
		c.audioQueue = c.audioQueue[:remaining]
	}
	c.audioReadBytes += int64(gap + copied)
	return gap + copied
}

func (c *ffiLocalController) noLockQueueAudio(frame backendFrame) {
	if frame.Audio.SampleRate > 0 {
		c.audioSampleRate = frame.Audio.SampleRate
	}
	if c.waitingForAudioPTS {
		// A selected track may start later than the current media position.
		// Preserve that position and emit its leading gap as bounded silence.
		c.firstAudioPTS = c.staticPosition
		c.waitingForAudioPTS = false
	}
	pcm := frame.Audio.PCM
	if c.audioNeedsAlignment && c.audioSampleRate > 0 {
		// Timestamps identify a discontinuity, not every resampled block's
		// exact sample count. Once aligned, preserve continuous PCM verbatim.
		start := audioFramesForDuration(frame.PTS-c.firstAudioPTS+time.Second/time.Duration(c.audioSampleRate)/2, c.audioSampleRate)
		queuedEnd := c.audioReadBytes/4 + c.audioGapFrames + int64(len(c.audioQueue)/4)
		if start > queuedEnd && len(c.audioQueue) == 0 {
			c.audioGapFrames += start - queuedEnd
		} else if start < queuedEnd {
			// Trim preroll or overlap with silence already supplied to the device.
			skip := int(min(queuedEnd-start, int64(len(pcm)/4))) * 4
			pcm = pcm[skip:]
		}
		// Entire blocks may still precede silence already emitted to keep the
		// video clock moving. Keep aligning until some current PCM survives.
		if len(pcm) > 0 {
			c.audioNeedsAlignment = false
		}
	}
	c.audioQueue = append(c.audioQueue, pcm...)
}

// Split whole seconds before multiplication to avoid overflowing long media.
func audioFramesForDuration(value time.Duration, rate int) int64 {
	return int64(value/time.Second)*int64(rate) + int64(value%time.Second)*int64(rate)/int64(time.Second)
}

func (c *ffiLocalController) noLockAudioSilence(buffer []byte, until time.Duration) int {
	if c.audioSampleRate <= 0 {
		return 0
	}
	if c.waitingForAudioPTS {
		c.firstAudioPTS = c.staticPosition
		c.waitingForAudioPTS = false
	}
	frames := audioFramesForDuration(until-c.firstAudioPTS, c.audioSampleRate) - c.audioReadBytes/4
	if frames <= 0 {
		return 0
	}
	n := int(min(int64(len(buffer)/4), frames)) * 4
	clear(buffer[:n])
	c.audioReadBytes += int64(n)
	if n > 0 {
		c.audioNeedsAlignment = true
	}
	return n
}

// The device may synchronously read from its source in Play (notably on
// Windows). Never hold the playback mutex across that callback.
func (c *ffiLocalController) noLockPlayAudioPlayer() {
	player, generation := c.audioPlayer, c.decodeGeneration
	c.mutex.Unlock()
	player.Play()
	c.mutex.Lock()
	if c.closed || generation != c.decodeGeneration || c.state != Playing {
		player.Pause()
	} else {
		c.audioPlaybackPosition = c.firstAudioPTS + player.Position()
		c.audioPlaybackTime = time.Now()
	}
}

func (c *ffiLocalController) noLockCreateAudioPlayer() error {
	factory := c.newAudioPlayer
	if factory == nil {
		factory = newEbitengineAudioPlayer
	}
	if ctx := audio.CurrentContext(); ctx != nil {
		c.audioSampleRate = ctx.SampleRate()
	}
	// Prime against actual decoded timestamps, not the average frame rate.
	// A VFR burst may fill the video queue before 200 ms of audio is ready.
	// Bound the device's synchronous prefill to what this queue can supply
	// without waiting for either the game thread or the new output's clock.
	bufferSize, err := c.noLockPrimeAudioOutput()
	if err != nil {
		return err
	}
	player, err := factory(&ffiAudioReader{controller: c, generation: c.decodeGeneration})
	if err != nil {
		return err
	}
	player.SetBufferSize(bufferSize)
	player.SetVolume(c.noLockEffectiveVolume())
	c.audioPlayer = player
	return nil
}

func (c *ffiLocalController) noLockPrimeAudioOutput() (time.Duration, error) {
	if c.audioSampleRate <= 0 {
		return ffiPlayerBufferSize, nil
	}
	wanted := audioFramesForDuration(ffiPlayerBufferSize, c.audioSampleRate)
	for !c.audioEOF && int64(len(c.audioQueue)/4)+c.audioGapFrames < wanted && len(c.videoQueue) < maxAudioReadAheadFrames {
		frame, err := c.readDecoderFrame(context.Background())
		if errors.Is(err, io.EOF) {
			c.audioEOF = true
			break
		}
		if err != nil {
			c.decodeErr = err
			return 0, err
		}
		switch frame.Kind {
		case backendFrameVideo:
			c.videoQueue = append(c.videoQueue, frame)
		case backendFrameAudio:
			c.noLockQueueAudio(frame)
		}
	}
	if c.audioEOF {
		return ffiPlayerBufferSize, nil // Read terminates at EOF instead of waiting.
	}
	available := int64(len(c.audioQueue)/4) + c.audioGapFrames
	if available >= wanted {
		return ffiPlayerBufferSize, nil
	}
	if available == 0 && len(c.videoQueue) > 0 {
		last := c.videoQueue[len(c.videoQueue)-1]
		available = audioFramesForDuration(last.PTS+last.Duration-c.staticPosition, c.audioSampleRate) - c.audioReadBytes/4
	}
	if available <= 0 {
		return 0, errors.New("avebi: buffered video has no positive audio prefill interval")
	}
	// Leave room for conversion rounding at the device boundary. At least one
	// PCM frame is needed: a zero duration means the device's default buffer.
	frames := max(int64(1), available/2)
	return min(ffiPlayerBufferSize, (time.Duration(frames)*time.Second+time.Duration(c.audioSampleRate)-1)/time.Duration(c.audioSampleRate)), nil
}

func newEbitengineAudioPlayer(source io.Reader) (ffiAudioPlayer, error) {
	ctx := audio.CurrentContext()
	if ctx == nil {
		return nil, ErrNilAudioContext
	}
	reader := newPrefetchAudioReader(source, ctx.SampleRate())
	player, err := ctx.NewPlayer(reader)
	if err != nil {
		reader.cancel()
		return nil, err
	}
	return &prefetchAudioPlayer{ffiAudioPlayer: player, reader: reader}, nil
}

func (c *ffiLocalController) noLockCloseAudioPlayer() error {
	c.decodeGeneration++
	if c.audioReady != nil {
		c.audioReady.Broadcast()
	}
	if c.audioPlayer == nil {
		return nil
	}
	if player, ok := c.audioPlayer.(interface{ cancelRead() }); ok {
		player.cancelRead()
	}
	c.audioPlayer.Pause()
	err := c.audioPlayer.Close()
	c.audioPlayer = nil
	c.audioEOF = false
	return err
}

func (c *ffiLocalController) noLockResetPlayback(position time.Duration) {
	c.decodeGeneration++
	c.noLockRecycleVideoFrames()
	c.audioQueue = c.audioQueue[:0]
	c.firstAudioPTS = position
	c.audioEOF = false
	c.audioReadBytes = 0
	c.audioGapFrames = 0
	c.audioNeedsAlignment = true
	c.audioPlaybackTime = time.Time{}
	c.audioClockFinished = false
	if c.audioReady != nil {
		c.audioReady.Broadcast()
	}
	c.waitingForAudioPTS = c.hasAudio
	c.staticPosition = position
	c.referencePosition = position
	c.referenceTime = time.Now()
	c.ended = false
	c.decodeErr = nil
}
