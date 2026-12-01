//go:build !ios && !android && (amd64 || arm64)

package main

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ebitenmcp "github.com/bstkhq/go-ebiten-mcp"
	"github.com/erparts/go-avebi"
	mediaplayer "github.com/erparts/go-avebi/examples/mediaplayer"
	"github.com/hajimehoshi/ebiten/v2"
)

const mcpTestMediaEnv = "AVEBI_MCP_TEST_MEDIA"

var (
	mcpTestMedia    string
	mcpFactoryCalls atomic.Int32
)

func TestMain(m *testing.M) {
	mcpTestMedia = os.Getenv(mcpTestMediaEnv)
	if mcpTestMedia == "" {
		os.Exit(m.Run())
	}
	if err := avebi.CreateAudioContextForMedia(mcpTestMedia); err != nil {
		fmt.Fprintf(os.Stderr, "mediaplayer MCP tests need media with audio: %v\n", err)
		os.Exit(2)
	}

	ebitenmcp.RunTests(
		m,
		func() ebiten.Game {
			// RunTests needs an initial game before tests begin. Keep that first
			// instance resource-free; ebitenmcp.T replaces it with the real one.
			if mcpFactoryCalls.Add(1) == 1 {
				return mediaplayer.New(mediaplayer.Options{})
			}
			game := mediaplayer.New(mediaplayer.Options{})
			_ = game.Open(mcpTestMedia)
			return game
		},
		ebitenmcp.WithName("avebi-ffmpeg-torture"),
		ebitenmcp.WithCaptureStage(ebitenmcp.StageOffscreen),
		ebitenmcp.WithState("player", func(current ebiten.Game) any {
			return current.(*mediaplayer.Game).Snapshot()
		}),
	)
}

type mcpTortureSnapshot = mediaplayer.Snapshot

func TestFFmpegMCPIntegrationAndTorture(t *testing.T) {
	if os.Getenv(mcpTestMediaEnv) == "" {
		t.Skip("set AVEBI_MCP_TEST_MEDIA to an H.264/AAC file")
	}

	driver := ebitenmcp.T(t)
	driver.Timeout = 30 * time.Second
	t.Cleanup(func() {
		driver.WithGame(func(current ebiten.Game) {
			if err := current.(*mediaplayer.Game).Close(); err != nil {
				t.Errorf("close torture player: %v", err)
			}
		})
	})

	initial := mcpSnapshot(t, driver)
	if !initial.HasAudio {
		t.Fatal("torture media did not select the audio controller")
	}
	if initial.Duration <= 0 {
		t.Fatalf("invalid media duration: %s", initial.Duration)
	}

	t.Log("phase: integration controls and captures")
	runMCPControlIntegration(t, driver)

	t.Log("phase: repeated play/pause/seek/stop torture")
	runMCPTorture(t, driver)

	if crash := driver.Runtime().Crash(); crash != nil {
		t.Fatalf("game crashed in %s at tick %d: %v\n%s", crash.Phase, crash.Tick, crash.Value, crash.Stack)
	}
}

func TestFFmpegMCPMultitrack(t *testing.T) {
	if os.Getenv("AVEBI_MCP_MULTITRACK") != "1" {
		t.Skip("set AVEBI_MCP_MULTITRACK with the multilingual fixture")
	}
	driver := ebitenmcp.T(t)
	driver.Timeout = 30 * time.Second
	t.Cleanup(func() { driver.WithGame(func(current ebiten.Game) { _ = current.(*mediaplayer.Game).Close() }) })
	driver.Tap(ebiten.KeyS)
	initial := mcpSnapshot(t, driver)
	if len(initial.AudioTracks) != 3 || len(initial.SubtitleTracks) != 3 {
		t.Fatalf("expected three audio/subtitle tracks: %+v", initial)
	}
	var previousPixels []byte
	for i, language := range []string{"spa", "eng", "cat"} {
		seekMCPPlayer(t, driver, 750*time.Millisecond)
		before := mcpSnapshot(t, driver)
		for n := 0; n < 4 && mcpSnapshot(t, driver).AudioTrack != i+1; n++ {
			driver.Tap(ebiten.KeyA)
		}
		for n := 0; n < 4 && mcpSnapshot(t, driver).SubtitleTrack != i+1; n++ {
			driver.Tap(ebiten.KeyC)
		}
		snapshot := mcpSnapshot(t, driver)
		if snapshot.State != avebi.Paused || snapshot.Position < before.Position || snapshot.Position > before.Position+time.Millisecond {
			t.Fatalf("paused language switch moved clock: before %+v after %+v", before, snapshot)
		}
		if snapshot.AudioTrack != i+1 || snapshot.SubtitleTrack != i+1 || snapshot.SubtitleTracks[i].Language != language || len(snapshot.Subtitles) == 0 {
			t.Fatalf("subtitle selection: %+v", snapshot)
		}
		capture := driver.Screenshot()
		pixels := subtitlePixels(capture, snapshot.SubtitleBounds)
		if i > 0 && bytes.Equal(previousPixels, pixels) {
			t.Fatal("rendered caption language did not change")
		}
		previousPixels = append(previousPixels[:0], pixels...)
		for n := 0; n < 4 && mcpSnapshot(t, driver).SubtitleTrack != -1; n++ {
			driver.Tap(ebiten.KeyC)
		}
		off := mcpSnapshot(t, driver)
		if off.SubtitleTrack != -1 || off.Position != snapshot.Position || off.FramePTS != snapshot.FramePTS {
			t.Fatal("caption negative control changed video or time")
		}
		if bytes.Equal(pixels, subtitlePixels(driver.Screenshot(), snapshot.SubtitleBounds)) {
			t.Fatal("caption region is identical with subtitles disabled")
		}
		for n := 0; n < 4 && mcpSnapshot(t, driver).SubtitleTrack != i+1; n++ {
			driver.Tap(ebiten.KeyC)
		}
		if dir := os.Getenv("AVEBI_MCP_CAPTURE_DIR"); dir != "" {
			file, err := os.Create(filepath.Join(dir, "subtitles-"+language+".png"))
			if err != nil {
				t.Fatal(err)
			}
			err = png.Encode(file, capture)
			closeErr := file.Close()
			if err != nil || closeErr != nil {
				t.Fatalf("capture: %v %v", err, closeErr)
			}
		}
		driver.Tap(ebiten.KeySpace)
		waitMCPSnapshot(t, driver, 3*time.Second, func(s mcpTortureSnapshot) bool {
			return s.State == avebi.Playing && s.Position > snapshot.Position+150*time.Millisecond && mcpAVSynced(s)
		})
		driver.Tap(ebiten.KeySpace)
	}
	for i := 0; i < 24; i++ {
		before := mcpSnapshot(t, driver)
		driver.Tap(ebiten.KeyA)
		after := mcpSnapshot(t, driver)
		if after.State != avebi.Paused || after.Position < before.Position || after.Position > before.Position+time.Millisecond {
			t.Fatalf("repeat paused switch moved position: %s -> %s", before.Position, after.Position)
		}
		if after.Error != "" {
			t.Fatal(after.Error)
		}
	}
	driver.Tap(ebiten.KeySpace)
	for i := 0; i < 6; i++ {
		seekMCPPlayer(t, driver, 500*time.Millisecond)
		driver.Tap(ebiten.KeyA)
		waitMCPSnapshot(t, driver, 3*time.Second, func(s mcpTortureSnapshot) bool {
			return s.State == avebi.Playing && s.Position > 650*time.Millisecond && mcpAVSynced(s)
		})
	}
	seekMCPPlayer(t, driver, initial.Duration-100*time.Millisecond)
	ended := waitMCPSnapshot(t, driver, 5*time.Second, func(s mcpTortureSnapshot) bool { return s.HasEnded && s.State == avebi.Stopped })
	if len(ended.Subtitles) != 0 {
		t.Fatal("subtitle remains after EOF")
	}
	driver.Tap(ebiten.KeyA)
	after := mcpSnapshot(t, driver)
	if !after.HasEnded || after.State != avebi.Stopped {
		t.Fatal("EOF selection restarted playback")
	}
	driver.Tap(ebiten.KeySpace)
	waitMCPSnapshot(t, driver, 3*time.Second, func(s mcpTortureSnapshot) bool {
		return s.State == avebi.Playing && s.Position > 300*time.Millisecond && !s.HasEnded
	})
	driver.Tap(ebiten.KeyL)
	seekMCPPlayer(t, driver, initial.Duration-100*time.Millisecond)
	waitMCPSnapshot(t, driver, 5*time.Second, func(s mcpTortureSnapshot) bool {
		return s.Looping && s.State == avebi.Playing && s.Position >= 300*time.Millisecond && s.Position < time.Second && len(s.Subtitles) > 0
	})
}

func runMCPControlIntegration(t *testing.T, driver *ebitenmcp.Driver) {
	t.Helper()

	// The example intentionally autoplays. Restart it here so short CI fixtures
	// cannot reach EOF while go-ebiten-mcp is attaching to the game.
	driver.Tap(ebiten.KeyS)
	driver.Tap(ebiten.KeySpace)
	playing := waitMCPSnapshot(t, driver, 3*time.Second, func(s mcpTortureSnapshot) bool {
		return s.State == avebi.Playing && s.FramePTS >= 500*time.Millisecond && mcpAVSynced(s)
	})
	if playing.YUVShader {
		t.Fatal("media-player example did not start on its default RGBA path")
	}
	sampleMCPAVSync(t, driver, 750*time.Millisecond)
	playingImage := driver.Screenshot()
	if !hasNonBlackPixels(playingImage.Pix) {
		t.Fatal("playing capture remained entirely black")
	}

	driver.Tap(ebiten.KeySpace)
	paused := mcpSnapshot(t, driver)
	if paused.State != avebi.Paused {
		t.Fatalf("state after pause = %v, want Paused", paused.State)
	}
	driver.Tap(ebiten.KeyArrowRight)
	seeked := mcpSnapshot(t, driver)
	wantSeek := min(paused.Position+time.Second, paused.Duration)
	if seeked.State != avebi.Paused {
		t.Fatalf("state after paused seek = %v, want Paused", seeked.State)
	}
	if seeked.VideoFrameRateNum <= 0 || seeked.VideoFrameRateDen <= 0 {
		t.Fatal("seek fixture has no frame rate")
	}
	frameDuration := time.Second * time.Duration(seeked.VideoFrameRateDen) / time.Duration(seeked.VideoFrameRateNum)
	if seeked.FramePTS+frameDuration+time.Nanosecond < wantSeek || seeked.FramePTS > wantSeek {
		t.Fatalf("frame PTS after seek = %s, want frame covering %s", seeked.FramePTS, wantSeek)
	}
	_ = driver.Screenshot()

	driver.Tap(ebiten.KeySpace)
	waitMCPSnapshot(t, driver, 3*time.Second, func(s mcpTortureSnapshot) bool {
		return s.State == avebi.Playing && s.Position > seeked.Position+50*time.Millisecond && mcpAVSynced(s)
	})
	driver.Tap(ebiten.KeyS)
	stopped := mcpSnapshot(t, driver)
	if stopped.State != avebi.Stopped || stopped.Position != 0 || stopped.HasEnded {
		t.Fatalf("manual stop = state %v, position %s, ended %v", stopped.State, stopped.Position, stopped.HasEnded)
	}

	driver.Tap(ebiten.KeySpace)
	seekMCPPlayer(t, driver, max(0, stopped.Duration-250*time.Millisecond))
	waitMCPSnapshot(t, driver, 5*time.Second, func(s mcpTortureSnapshot) bool {
		// State and HasEnded are separate synchronized API calls. HasEnded can
		// advance the playback clock to EOF after State was sampled, so wait
		// until the following snapshot observes the stable stopped state too.
		return s.HasEnded && s.State == avebi.Stopped
	})
	driver.Tap(ebiten.KeySpace)
	replayed := waitMCPSnapshot(t, driver, 3*time.Second, func(s mcpTortureSnapshot) bool {
		return s.State == avebi.Playing && !s.HasEnded && s.Position >= 75*time.Millisecond && s.Position < s.Duration && mcpAVSynced(s)
	})
	if replayed.FramePTS >= replayed.Duration {
		t.Fatalf("replay retained end frame PTS %s", replayed.FramePTS)
	}
	driver.Tap(ebiten.KeyS)

	driver.Tap(ebiten.KeyL)
	driver.Tap(ebiten.KeySpace)
	seekMCPPlayer(t, driver, max(0, stopped.Duration-150*time.Millisecond))
	looped := waitMCPSnapshot(t, driver, 3*time.Second, func(s mcpTortureSnapshot) bool {
		return s.Looping && s.State == avebi.Playing && s.Position < 500*time.Millisecond && mcpAVSynced(s)
	})
	if looped.HasEnded {
		t.Fatal("looping playback was reported as ended")
	}
	driver.Tap(ebiten.KeyL)
	driver.Tap(ebiten.KeyS)
}

func sampleMCPAVSync(t *testing.T, driver *ebitenmcp.Driver, duration time.Duration) {
	t.Helper()
	deadline := time.Now().Add(duration)
	for time.Now().Before(deadline) {
		snapshot := mcpSnapshot(t, driver)
		if snapshot.State != avebi.Playing {
			t.Fatalf("player stopped during A/V sync sampling: %#v", snapshot)
		}
		assertMCPAVSync(t, snapshot)
		time.Sleep(25 * time.Millisecond)
	}
}

const mcpAVSyncTolerance = 300 * time.Millisecond

func assertMCPAVSync(t *testing.T, snapshot mcpTortureSnapshot) {
	t.Helper()
	if mcpAVSynced(snapshot) {
		return
	}
	drift := snapshot.FramePTS - snapshot.Position
	if drift < 0 {
		drift = -drift
	}
	t.Fatalf(
		"audio/video drift = %s (audio clock %s, video PTS %s), tolerance %s",
		drift,
		snapshot.Position,
		snapshot.FramePTS,
		mcpAVSyncTolerance,
	)
}

func mcpAVSynced(snapshot mcpTortureSnapshot) bool {
	drift := snapshot.FramePTS - snapshot.Position
	return drift >= -mcpAVSyncTolerance && drift <= mcpAVSyncTolerance
}

func runMCPTorture(t *testing.T, driver *ebitenmcp.Driver) {
	t.Helper()

	cycles := envPositiveInt(t, "AVEBI_MCP_TORTURE_CYCLES", 100)
	warmup := min(10, cycles)
	runMCPCycles(t, driver, warmup)
	base := sampleMCPProcess(t, driver)

	firstHalf := cycles / 2
	runMCPCycles(t, driver, firstHalf)
	middle := sampleMCPProcess(t, driver)
	runMCPCycles(t, driver, cycles-firstHalf)
	end := sampleMCPProcess(t, driver)

	t.Logf("torture cycles=%d base={%s} middle={%s} end={%s}", cycles, base, middle, end)
	assertMCPProcessGrowth(t, driver, base, middle, end)
}

func assertMCPProcessGrowth(t *testing.T, driver *ebitenmcp.Driver, base, middle, end processSample) {
	t.Helper()
	maxHeap := uint64(envPositiveInt(t, "AVEBI_MCP_MAX_HEAP_GROWTH_MB", 16)) << 20
	maxRSS := uint64(envPositiveInt(t, "AVEBI_MCP_MAX_RSS_GROWTH_MB", 64)) << 20
	maxGoroutines := envPositiveInt(t, "AVEBI_MCP_MAX_GOROUTINE_GROWTH", 8)
	maxFDs := envPositiveInt(t, "AVEBI_MCP_MAX_FD_GROWTH", 8)

	var problems []string
	if growth(base.heapAlloc, end.heapAlloc) > maxHeap || growth(middle.heapAlloc, end.heapAlloc) > maxHeap {
		problems = append(problems, fmt.Sprintf("heap growth exceeds %s", bytesIEC(maxHeap)))
	}
	if base.rss > 0 && (growth(base.rss, end.rss) > maxRSS || growth(middle.rss, end.rss) > maxRSS) {
		problems = append(problems, fmt.Sprintf("RSS growth exceeds %s", bytesIEC(maxRSS)))
	}
	if end.goroutines-base.goroutines > maxGoroutines {
		problems = append(problems, fmt.Sprintf("goroutines grew by %d", end.goroutines-base.goroutines))
	}
	if base.fds >= 0 && end.fds-base.fds > maxFDs {
		problems = append(problems, fmt.Sprintf("file descriptors grew by %d", end.fds-base.fds))
	}
	if crash := driver.Runtime().Crash(); crash != nil {
		problems = append(problems, fmt.Sprintf("captured panic in %s at tick %d: %v", crash.Phase, crash.Tick, crash.Value))
	}
	if len(problems) > 0 {
		t.Fatalf("torture checks failed: %s\n\n%s", strings.Join(problems, "; "), goroutineDump())
	}
}

func runMCPCycles(t *testing.T, driver *ebitenmcp.Driver, cycles int) {
	t.Helper()
	for cycle := 0; cycle < cycles; cycle++ {
		driver.Tap(ebiten.KeySpace)
		if cycle%10 == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		driver.Tap(ebiten.KeySpace)
		driver.Tap(ebiten.KeyArrowRight)
		driver.Tap(ebiten.KeyArrowLeft)
		if cycle%4 == 0 {
			driver.Tap(ebiten.KeyL)
			driver.Tap(ebiten.KeyL)
		}
		driver.Tap(ebiten.KeySpace)
		driver.Tap(ebiten.KeyS)

		if cycle%10 == 0 {
			snapshot := mcpSnapshot(t, driver)
			if snapshot.Error != "" {
				t.Fatalf("cycle %d: %s", cycle, snapshot.Error)
			}
			if snapshot.State != avebi.Stopped || snapshot.HasEnded {
				t.Fatalf("cycle %d ended in state %v, ended=%v", cycle, snapshot.State, snapshot.HasEnded)
			}
			if crash := driver.Runtime().Crash(); crash != nil {
				t.Fatalf("cycle %d crashed in %s: %v\n%s", cycle, crash.Phase, crash.Value, crash.Stack)
			}
		}
	}
}

func mcpSnapshot(t *testing.T, driver *ebitenmcp.Driver) mcpTortureSnapshot {
	t.Helper()
	var result mcpTortureSnapshot
	driver.WithGame(func(current ebiten.Game) {
		result = current.(*mediaplayer.Game).Snapshot()
	})
	if result.Error != "" {
		t.Fatalf("player state: %s", result.Error)
	}
	return result
}

func waitMCPSnapshot(t *testing.T, driver *ebitenmcp.Driver, timeout time.Duration, condition func(mcpTortureSnapshot) bool) mcpTortureSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last mcpTortureSnapshot
	for {
		last = mcpSnapshot(t, driver)
		if condition(last) {
			return last
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition not reached; last state: %#v", last)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func seekMCPPlayer(t *testing.T, driver *ebitenmcp.Driver, position time.Duration) {
	t.Helper()
	var err error
	driver.WithGame(func(current ebiten.Game) {
		err = current.(*mediaplayer.Game).Seek(position)
	})
	if err != nil {
		t.Fatalf("seek player: %v", err)
	}
}

func hasNonBlackPixels(pixels []byte) bool {
	for offset := 0; offset+3 < len(pixels); offset += 4 {
		if pixels[offset] != 0 || pixels[offset+1] != 0 || pixels[offset+2] != 0 {
			return true
		}
	}
	return false
}

type processSample struct {
	heapAlloc  uint64
	heapInuse  uint64
	heapObject uint64
	rss        uint64
	goroutines int
	fds        int
}

func (s processSample) String() string {
	return fmt.Sprintf("heap=%s inuse=%s objects=%d rss=%s goroutines=%d fds=%d",
		bytesIEC(s.heapAlloc), bytesIEC(s.heapInuse), s.heapObject, bytesIEC(s.rss), s.goroutines, s.fds)
}

func sampleMCPProcess(t *testing.T, driver *ebitenmcp.Driver) processSample {
	t.Helper()
	driver.Runtime().Pause()
	defer driver.Runtime().Resume()
	time.Sleep(200 * time.Millisecond)
	runtime.GC()
	debug.FreeOSMemory()
	runtime.GC()

	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return processSample{
		heapAlloc:  stats.HeapAlloc,
		heapInuse:  stats.HeapInuse,
		heapObject: stats.HeapObjects,
		rss:        processRSS(),
		goroutines: runtime.NumGoroutine(),
		fds:        processFDs(),
	}
}

func processRSS() uint64 {
	if runtime.GOOS != "linux" {
		return 0
	}
	contents, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(contents))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return pages * uint64(os.Getpagesize())
}

func processFDs() int {
	if runtime.GOOS != "linux" {
		return -1
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(entries)
}

func envPositiveInt(t *testing.T, name string, fallback int) int {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		t.Fatalf("%s must be a positive integer, got %q", name, value)
	}
	return parsed
}

func growth(before, after uint64) uint64 {
	if after <= before {
		return 0
	}
	return after - before
}

func bytesIEC(value uint64) string {
	const mib = 1 << 20
	return fmt.Sprintf("%.1f MiB", float64(value)/mib)
}

func goroutineDump() string {
	var buffer bytes.Buffer
	if profile := pprof.Lookup("goroutine"); profile != nil {
		_ = profile.WriteTo(&buffer, 2)
	}
	const limit = 24 << 10
	if buffer.Len() > limit {
		return buffer.String()[:limit] + "\n... truncated ..."
	}
	return buffer.String()
}

// Ignore the track-index HUD and playback controls: only actual caption pixels
// at a fixed video frame can establish that subtitle rendering changed.
func subtitlePixels(frame *image.RGBA, bounds image.Rectangle) []byte {
	bounds = bounds.Intersect(frame.Bounds())
	var pixels []byte
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		i := frame.PixOffset(bounds.Min.X, y)
		pixels = append(pixels, frame.Pix[i:i+bounds.Dx()*4]...)
	}
	return pixels
}
