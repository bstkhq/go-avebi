package avebi

import (
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxSubtitleBytes = 16 << 20
	maxSubtitleCues  = 100000
)

// SubtitleCue is plain UTF-8 text active on [Start, End) in media time.
// Overlapping cues and authored line breaks are preserved.
type SubtitleCue struct {
	Start time.Duration
	End   time.Duration
	Text  string
}

type subtitleTimeline struct {
	cues   []SubtitleCue
	maxEnd []time.Duration
}

func newSubtitleTimeline(cues []SubtitleCue) (subtitleTimeline, error) {
	if len(cues) > maxSubtitleCues {
		return subtitleTimeline{}, fmt.Errorf("avebi: too many subtitle cues")
	}
	t := subtitleTimeline{cues: append([]SubtitleCue(nil), cues...), maxEnd: make([]time.Duration, len(cues))}
	total := 0
	for _, cue := range t.cues {
		if cue.Start < 0 || cue.End <= cue.Start || !utf8.ValidString(cue.Text) {
			return subtitleTimeline{}, fmt.Errorf("avebi: invalid subtitle cue")
		}
		total += len(cue.Text)
		if total > maxSubtitleBytes {
			return subtitleTimeline{}, fmt.Errorf("avebi: subtitle text exceeds 16 MiB")
		}
	}
	sort.SliceStable(t.cues, func(i, j int) bool { return t.cues[i].Start < t.cues[j].Start })
	for i, cue := range t.cues {
		t.maxEnd[i] = cue.End
		if i > 0 {
			t.maxEnd[i] = max(t.maxEnd[i], t.maxEnd[i-1])
		}
	}
	return t, nil
}

func (t subtitleTimeline) at(position time.Duration) []SubtitleCue {
	return t.appendAt(nil, position)
}

func (t subtitleTimeline) appendAt(dst []SubtitleCue, position time.Duration) []SubtitleCue {
	start := sort.Search(len(t.maxEnd), func(i int) bool { return t.maxEnd[i] > position })
	for i := start; i < len(t.cues) && t.cues[i].Start <= position; i++ {
		if t.cues[i].End > position {
			dst = append(dst, t.cues[i])
		}
	}
	return dst
}

var srtTimestamp = regexp.MustCompile(`^(\d+):([0-5]\d):([0-5]\d)[,.](\d{3})$`)

func parseSRTTimestamp(value string) (time.Duration, error) {
	m := srtTimestamp.FindStringSubmatch(strings.TrimSpace(value))
	if m == nil {
		return 0, fmt.Errorf("avebi: invalid SRT timestamp %q", value)
	}
	hours, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || hours > math.MaxInt64/int64(time.Hour)-1 {
		return 0, fmt.Errorf("avebi: SRT timestamp overflows")
	}
	minutes, _ := strconv.Atoi(m[2])
	seconds, _ := strconv.Atoi(m[3])
	millis, _ := strconv.Atoi(m[4])
	return time.Duration(hours)*time.Hour + time.Duration(minutes)*time.Minute + time.Duration(seconds)*time.Second + time.Duration(millis)*time.Millisecond, nil
}

// ParseSRT reads bounded UTF-8 SubRip text (at most 16 MiB / 100,000 cues).
// Numbered or unnumbered cues, BOM, CRLF and overlapping intervals are accepted.
// Whitespace-separated settings after the end timestamp are ignored.
// Malformed timestamps and invalid intervals return errors, never partial cues.
func ParseSRT(reader io.Reader) ([]SubtitleCue, error) {
	if reader == nil {
		return nil, fmt.Errorf("avebi: nil SRT reader")
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxSubtitleBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSubtitleBytes || !utf8.Valid(data) {
		return nil, fmt.Errorf("avebi: SRT must be UTF-8 and at most 16 MiB")
	}
	input := strings.TrimPrefix(string(data), "\ufeff")
	input = strings.ReplaceAll(strings.ReplaceAll(input, "\r\n", "\n"), "\r", "\n")
	// Iterate without allocating one string header per line. A file containing
	// only newlines should use space proportional to its bytes, not its lines.
	lineNumber := 0
	nextLine := func() (string, bool) {
		if input == "" {
			return "", false
		}
		line, rest, _ := strings.Cut(input, "\n")
		input = rest
		lineNumber++
		return line, true
	}
	var cues []SubtitleCue
	for line, ok := nextLine(); ok; line, ok = nextLine() {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !strings.Contains(line, "-->") {
			if _, err := strconv.Atoi(strings.TrimSpace(line)); err != nil {
				return nil, fmt.Errorf("avebi: invalid SRT sequence at line %d", lineNumber)
			}
			line, ok = nextLine()
			if !ok {
				return nil, fmt.Errorf("avebi: missing SRT timing")
			}
		}
		startText, endText, found := strings.Cut(line, "-->")
		if !found {
			return nil, fmt.Errorf("avebi: invalid SRT timing at line %d", lineNumber)
		}
		start, err := parseSRTTimestamp(startText)
		if err != nil {
			return nil, err
		}
		// Position hints and converted WebVTT settings follow whitespace after
		// the end timestamp. They are accepted but not rendered as layout.
		endText = strings.TrimSpace(endText)
		if split := strings.IndexFunc(endText, unicode.IsSpace); split >= 0 {
			endText = endText[:split]
		}
		end, err := parseSRTTimestamp(endText)
		if err != nil {
			return nil, err
		}
		var text strings.Builder
		for line, ok := nextLine(); ok && strings.TrimSpace(line) != ""; line, ok = nextLine() {
			if text.Len() != 0 {
				text.WriteByte('\n')
			}
			text.WriteString(line)
		}
		if text.Len() == 0 {
			return nil, fmt.Errorf("avebi: empty SRT cue")
		}
		cues = append(cues, SubtitleCue{start, end, text.String()})
		if len(cues) > maxSubtitleCues {
			return nil, fmt.Errorf("avebi: too many SRT cues")
		}
	}
	timeline, err := newSubtitleTimeline(cues)
	return timeline.cues, err
}

var assOverride = regexp.MustCompile(`\{\\[^}]*\}`)

// FFmpeg decodes mov_text and SubRip into ASS event strings with eight header
// fields. This is a plain-text presentation API, not an ASS layout engine.
func subtitlePlainText(value string, ass bool) string {
	if ass {
		parts := strings.SplitN(value, ",", 9)
		if len(parts) == 9 {
			value = parts[8]
		}
		value = assOverride.ReplaceAllString(value, "")
		value = strings.NewReplacer(`\N`, "\n", `\n`, "\n", `\h`, "\u00a0").Replace(value)
	}
	return value
}
