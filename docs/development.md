# Development and testing

This document describes avebi's go-ffmpeg-ffi dependency, compatibility CI and
opt-in media tests. User-facing installation and playback examples belong in
the project [README](../README.md).

## go-ffmpeg-ffi dependency

Avebi uses the published go-ffmpeg-ffi release with multitrack support and
preferred-stream queries on the existing input:

```text
github.com/bstkhq/go-ffmpeg-ffi v1.3.0
```

Applications do not need a dependency override.

The dependency includes the fixes required by avebi:

- the correct FFmpeg 6 `AVFrame` audio layout;
- the correct `swr_convert` argument order;
- runtime ABI selection and validation for FFmpeg 5.1 through 9;
- automatic platform-aware hardware decoding with software fallback.
- reusable hardware-device contexts across repeated player opens.
- independent stream descriptions, transactional audio selection and bounded
  text subtitle decoding released in v1.2.0;
- `BestStream` queries on the existing input, allowing silent opens to retain
  the native default without reopening the source.

This is a normal module dependency. Downstream applications do not need a
`replace` directive.

## Compatibility CI

`.github/workflows/ffmpeg-integration.yml` runs required jobs for FFmpeg 5.1, 6,
7, 8 and 9 on Linux `amd64`, plus FFmpeg 5.1 on native Linux `arm64`. Each job:

1. generates a short H.264/AAC fixture;
2. asserts the loaded libavutil, libavcodec and libavformat family;
3. runs the complete Go test suite with a paced audio sink;
4. drives the media-player example through the go-ebiten-mcp API for 100 control
   and stress cycles;
5. verifies three audio and subtitle languages, paused/running switching,
   audio off/on, EOF, replay and looping on a 720p multilingual fixture.

The jobs build the pinned FFmpeg 5.1.9, 6.1.6, 7.1.5, 8.1.2 and 9.0.1 release tarballs
and cache the results. This makes ABI selection deterministic instead of relying
on the runner's system packages.

`.github/workflows/platform-integration.yml` validates the operating-system
surface separately:

- native FFmpeg playback tests on Linux `arm64`, macOS `amd64`/`arm64` and
  Windows `amd64`;
- complete Windows compilation on `amd64` and `arm64`;
- Android API 33 package/test compilation and complete `apk-ebiten-builder` APK
  assembly with FFmpeg 8 on `amd64` and `arm64`;
- iOS 13 device/simulator package and test compilation.

Keeping the workflows separate avoids repeating the complete FFmpeg release
matrix on every operating system. See [platform support](platforms.md) for the
evidence represented by each job.

## Real-media integration tests

The root integration tests are opt-in. Provide media containing both video and
audio, and configure a working real-time audio sink when enabling the audio
controller test:

```sh
AVEBI_EXPECT_FFMPEG_MAJOR=7 \
AVEBI_TEST_MEDIA=/path/to/video-with-audio.mp4 \
AVEBI_TEST_AUDIO=1 \
  ebitenmcp run --gpu -- go test -count=1 ./...
```

`AVEBI_EXPECT_FFMPEG_MAJOR` accepts `5` (5.1 only), `6`, `7`, `8` or `9` and
verifies the actual core libraries loaded by go-ffmpeg-ffi.

## go-ebiten-mcp integration and stress test

The media-player test drives the same shared game used by the desktop and
mobile examples through the go-ebiten-mcp Go API. It exercises play, pause,
paused seek, resume, stop, natural EOF, replay and looping. It also captures an
offscreen frame and watches the Go heap, process RSS, goroutine count and open
file descriptors for suspicious growth.

Record the CPU limit and `GOMAXPROCS` when comparing RSS samples. Native
allocator arenas and GPU drivers contribute to process RSS independently of the
Go heap. A 64-thread workstation is not equivalent to a four-core deployment.
Use a declared CPU budget for repeatable deployment qualification; do not raise
memory thresholds or trim the native allocator inside the acceptance test.

Avebi runs each FFmpeg decoder on a dedicated OS thread, including opening,
reading, seeking, track selection and cleanup. Embedded subtitle scans use a
separate worker so they do not hold up the active decoder. At most two idle
workers are retained between opens; additional active players get independent
workers, which exit when released if the idle pool is full. Closing a player
still frees its codecs, frames, scaler and resampler. The idle workers retain
only their goroutines and threads, not an open player or media file. This keeps
repeated native allocations on reusable threads instead of spreading them
across allocator arenas as Go goroutines migrate. It does not change CPU
affinity, `GOMAXPROCS`, FFmpeg codec threading or process allocator settings.

```sh
AVEBI_MCP_TEST_MEDIA=/path/to/video-with-audio.mp4 \
AVEBI_MCP_TORTURE_CYCLES=500 \
  ebitenmcp run --gpu -- \
  go test -count=1 \
  -run '^TestFFmpegMCPIntegrationAndTorture$' -v ./examples/mediaplayer/desktop
```

The default is 100 control cycles. The thresholds can be adjusted with:

- `AVEBI_MCP_MAX_HEAP_GROWTH_MB`
- `AVEBI_MCP_MAX_RSS_GROWTH_MB`
- `AVEBI_MCP_MAX_GOROUTINE_GROWTH`
- `AVEBI_MCP_MAX_FD_GROWTH`

These thresholds detect regressions; a single RSS increase is not by itself
proof of a native allocation leak. Repeat suspicious runs with more cycles and
compare the midpoint and final samples.

## Multitrack regressions

The regular suite generates a small H.264 MP4 with three distinct audio tones
and three UTF-8 `mov_text` subtitle streams. It verifies the decoded frequency,
resampling, seek preroll, audio tail, retained decoder, subtitle timing and
selection errors. The FFmpeg CLI must provide libx264, AAC and mov_text encoders.
The selected runtime must provide the corresponding decoders; matrix builds
explicitly enable mov_text.

For real Ebitengine playback with pause, repeated running/paused track changes,
audio off/on, subtitle captures, EOF, replay and loop:

```sh
python3 scripts/create-multitrack-fixture.py .build/multitrack.mp4
AVEBI_MCP_TEST_MEDIA="$PWD/.build/multitrack.mp4" \
AVEBI_MCP_MULTITRACK=1 AVEBI_MCP_CAPTURE_DIR="$PWD/.build" \
  ebitenmcp run --gpu -- go test -count=1 -timeout=120s \
  -run '^TestFFmpegMCPMultitrack$' -v ./examples/mediaplayer/desktop
```

Configure a paced audio output for this test. Captures contain actual decoded
subtitles; tone checks verify track identity without a subjective listening
claim. These tests are not a Raspberry Pi 4 benchmark.

## Routine checks

```sh
ebitenmcp run --gpu -- go test -count=1 ./...
go vet ./...
```

Run `actionlint` after changing GitHub Actions workflows.

Android and iOS cross-compilation use the same scripts as CI:

```sh
./scripts/verify-android-build.sh arm64
./scripts/verify-ios-build.sh iphoneos arm64
```

They require the pinned Android NDK or the corresponding Xcode SDK. Desktop and
Android builds of the player live together at `examples/mediaplayer`.

CI generates the multilingual fixture before selecting the decoder-only FFmpeg
shared libraries, then passes it through `AVEBI_MULTITRACK_MEDIA`. This keeps
the system FFmpeg encoder on its matching system libraries. Local tests generate
the same fixture when that environment variable is unset.

The embedded MP4 subtitle codec is reported as `mov_text` at runtime, but
FFmpeg configure names its decoder `movtext`. CI checks the generated decoder
configuration before building so a misspelled component cannot silently disappear.
