# Multilingual MP4 playback

A single MP4 can contain one video track, several audio languages and text
subtitle tracks. Import SRT as MP4 `mov_text`; do not burn the text into the
video. Avebi decodes the selected audio and retains the existing video decoder
when changing language. It does not keep a video copy for each language.

## Selection

Create the Ebitengine audio context once, before opening players. All audio
tracks are resampled to its rate unless `RejectSampleRateMismatch` is enabled.
Track selectors use 1-based catalog positions. `StreamIndex` is container metadata,
not a selector. Audio `0` restores FFmpeg's default; `-1` disables either kind.
Language tags are container metadata, usually ISO 639-2 (`spa`, `eng`, `cat`);
avebi does not guess missing metadata or automatically pair tracks.

```go
audio.NewContext(48000)
player, err := avebi.NewPlayer("tutorial.mp4")
if err != nil {
    return err
}
// Close the player when its owning game/screen is finished with it.
for i, track := range player.AudioTracks() {
    if track.Language == "eng" {
        if err := player.SelectAudioTrack(i+1); err != nil {
            return err
        }
        break
    }
}
for i, track := range player.SubtitleTracks() {
    if track.Language == "eng" && track.Supported {
        if err := player.SelectSubtitleTrack(ctx, i+1); err != nil {
            return err
        }
        break
    }
}
return player.Play()
```

Here `audio` is `github.com/hajimehoshi/ebiten/v2/audio` and `ctx` is a
`context.Context` for loading the subtitles. Catalogs contain independent Go
values, with no native codec pointers exposed to callers.

For initial audio selection, pass `PlayerOptions{AudioTrack: n}` to
`NewPlayerWithOptions`: zero selects FFmpeg's preferred stream, positive n
selects `AudioTracks()[n-1]`, and -1 disables audio without opening an audio
codec or seeking. The deprecated `DisableAudio: true` is equivalent to -1 and
takes precedence. `SelectedAudioTrack()` returns 1..N or -1, never zero.

The native default is captured before any explicit initial selection. If opened
silently, the default is resolved lazily from a separate metadata-only demuxer
on the first `SelectAudioTrack(0)`, then cached. It is not guessed from the first
track or a default flag. This requires the local source to remain unchanged
and reopenable as a regular file. The probe verifies file identity, size and modification time, reads from the verified descriptor with a five-second FFmpeg context deadline (not an absolute timeout for an already-blocked filesystem operation), and rejects changed sources before switching playback. It may demux packets but does not open a playback codec. No second decoder/probe is opened for silent playback itself.
Live-stream players continue to open video-only and cannot switch tracks.

Subtitles start disabled. Select n > 0 for `SubtitleTracks()[n-1]`, or -1 to
turn them off. Zero is intentionally invalid: no automatic subtitle selection
is implied. `SelectedSubtitleTrack()` returns the same 1-based position.

During playback, `SelectAudioTrack(index)` seeks to the current audio-master
position, clears buffered old audio and video frames, and trims audio preroll.
The video codec/device remains open, though its decode state is flushed. Pause,
volume, mute and loop settings survive; a switch after EOF stays stopped.
The switch is synchronous and may introduce a short pause. It is not a
sample-continuous crossfade. `SelectAudioTrack(-1)` disables audio and uses the
video playback clock; selecting a track restores the audio clock.
Each output owns a reader tied to its playback generation, so a retired output
cannot consume the new track. Device startup is outside the state mutex because
some platforms synchronously read the first buffer.

Audio reads retain at most 16 decoded video frames. If audio is absent over a
video interval, silence is supplied on demand up to the buffered video time;
late PCM overlapping that interval is trimmed. Superseded queued video frames
are released when rendering is suspended. Once audio is drained, any remaining
video time advances at wall-clock speed, rather than jumping to the container's
end. Pause, seek and replay reset or preserve that clock as appropriate.

An invalid index or incompatible audio context leaves playback unchanged.
A native seek failure stops playback because the demuxer position may have
changed even when its old audio selection is retained. Inspect the returned
error and recover with a successful seek or reopen. Live-stream players return
`ErrTrackSelectionUnavailable` from the selection APIs.

Use Player methods on the Ebitengine thread, just like `Seek` and
`CurrentFrame`; arbitrary concurrent Player method calls are not supported.

## Subtitles and resource limits

`SelectSubtitleTrack(ctx, index)` opens a separate demuxer and decodes only that
subtitle stream. It scans the file's packets without decoding video or audio,
then closes its native resources. Only the selected cue timeline remains in
memory. Loading is synchronous, cancellable, and can take time on large files.
Failure leaves the old subtitle selection intact. Use `-1` to disable subtitles.

`SetSRT(reader)` loads an external UTF-8 SRT, with or without a BOM. It accepts
CRLF, numbered or unnumbered cues, overlapping intervals and explicit line
breaks. Whitespace-separated SubRip position hints or converted WebVTT settings
after the end timestamp are accepted and ignored. The start remains strict.
Invalid times/UTF-8 return an error rather than partial captions.
The reader remains the caller's responsibility. `SelectedSubtitleTrack()`
returns `-2` for external SRT, `-1` for off, or a 1-based embedded track position.

Both paths limit a timeline to 100,000 cues and 16 MiB of text; SRT input itself
is limited to 16 MiB. Embedded timestamps must be nonnegative and have valid
end times. Supported embedded codecs are `mov_text`, `subrip`, `ass`, `ssa` and
`text`; bitmap subtitles are not supported. ASS headers/overrides are reduced
to plain text. A native until-next marker remains active until the next decoded
replacement or clear event; it is not interpreted as a finite 49-day interval.
Fonts, karaoke, positioning and drawing effects are not retained.
External SRT markup is treated as literal text, not interpreted as HTML.

`CurrentSubtitles()` returns copies of all cues active on `[Start, End)` at the
playback position. Paused cues remain visible; stopped/ended players show none.
Seek and looping use the same timeline; there is no independent subtitle timer.

`avebi.DrawSubtitles(viewport, cues, face)` is a package function, independent of
Player. Obtain `cues` from `CurrentSubtitles()` and pass a viewport covering the
visible video (or a subimage for your own caption region). A nil face uses Go
Regular at 5% of `min(height, width*9/16)`; long authored lines shrink to fit.
A supplied Ebitengine `text.Face` keeps its own font and size, supports its own
scripts and is never mutated. Oversized custom text is clipped to the viewport.
Authored newlines remain intact; no automatic reflow is applied. A translucent
black background provides contrast. The helper rejects more than 4,096 active
characters. Video frames returned by `CurrentFrame` remain unchanged.

```go
cues, err := player.CurrentSubtitles()
if err != nil { return err }
return avebi.DrawSubtitles(viewport, cues, nil)
```

## Package one video and three languages

Inputs should share the same origin and duration. This copies the picture
without re-encoding it, encodes the complete audio mixes as AAC, and converts
the three SRT tracks to MP4 text subtitles:

```sh
ffmpeg -i picture.mp4 -i es.wav -i en.wav -i ca.wav \
  -i es.srt -i en.srt -i ca.srt \
  -map 0:v:0 -map 1:a:0 -map 2:a:0 -map 3:a:0 \
  -map 4:s:0 -map 5:s:0 -map 6:s:0 \
  -c:v copy -c:a aac -b:a 192k -c:s mov_text \
  -metadata:s:a:0 language=spa -metadata:s:s:0 language=spa \
  -metadata:s:a:1 language=eng -metadata:s:s:1 language=eng \
  -metadata:s:a:2 language=cat -metadata:s:s:2 language=cat \
  -movflags +faststart tutorial.mp4
```

This does not validate the source duration, audio levels or translation. Check
the resulting tracks and timestamps with `ffprobe`, then exercise language
changes, seeking, looping and EOF in the player. Physical Raspberry Pi 4
performance remains a separate acceptance test; desktop results do not prove it.
