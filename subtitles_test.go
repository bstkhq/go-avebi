package avebi

import (
	"strings"
	"testing"
	"time"
)

func TestSRTTimelineSeeksOverlapAndCopies(t *testing.T) {
	cues, err := ParseSRT(strings.NewReader("\ufeff1\r\n00:00:00,250 --> 00:00:01,500\r\nBon dia, món!\r\nSegona línia\r\n\r\n2\r\n00:00:01,000 --> 00:00:02,000\r\nHello\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	timeline, err := newSubtitleTimeline(cues)
	if err != nil {
		t.Fatal(err)
	}
	cues[0].Text = "changed"
	for _, test := range []struct {
		ms    int
		count int
	}{{0, 0}, {250, 1}, {1000, 2}, {1500, 1}, {2000, 0}, {300, 1}} {
		got := timeline.at(time.Duration(test.ms) * time.Millisecond)
		if len(got) != test.count {
			t.Fatalf("at %d: %+v", test.ms, got)
		}
	}
	first := timeline.at(time.Second)
	if first[0].Text != "Bon dia, món!\nSegona línia" {
		t.Fatalf("text = %q", first[0].Text)
	}
	first[0].Text = "mutated"
	if timeline.at(time.Second)[0].Text == "mutated" {
		t.Fatal("returned cues share storage")
	}
}

func TestSRTRejectsMalformedAndOversizedInput(t *testing.T) {
	for _, input := range []string{
		"1\n00:00:02,000 --> 00:00:01,000\nwrong",
		"1\n00:00:01,000 --> 00:00:01,000\nempty interval",
		"1\n00:60:00,000 --> 00:61:00,000\ninvalid",
		"1\n999999999999999999:00:00,000 --> 999999999999999999:00:01,000\nbig",
		"1\n00:00:01,000 --> 00:00:02,000\n\xff",
		"1\n", strings.Repeat("x", maxSubtitleBytes+1),
	} {
		if _, err := ParseSRT(strings.NewReader(input)); err == nil {
			t.Fatalf("accepted malformed SRT (length %d)", len(input))
		}
	}
}

func TestASSPlainTextPreservesCommasAndNewlines(t *testing.T) {
	got := subtitlePlainText(`0,0,Default,,0,0,0,,{\i1}Hola, món!{\i0}\NNext\hline`, true)
	if got != "Hola, món!\nNext\u00a0line" {
		t.Fatalf("ASS plain text: %q", got)
	}
	if got := subtitlePlainText("plain, text", false); got != "plain, text" {
		t.Fatal(got)
	}
}

func TestSRTBlankLinesDoNotAllocateLineTable(t *testing.T) {
	input := strings.Repeat("\n", 1<<20)
	result := testing.Benchmark(func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			cues, err := ParseSRT(strings.NewReader(input))
			if err != nil || len(cues) != 0 {
				b.Fatal("blank input produced cues", err)
			}
		}
	})
	if got := result.AllocedBytesPerOp(); got > 12<<20 {
		t.Fatalf("1 MiB blank SRT allocated %d bytes", got)
	}
}

func TestSRTEndSettingsDoNotRelaxStartTimestamp(t *testing.T) {
	for _, suffix := range []string{" X1:100 X2:600 Y1:50 Y2:100", " align:center position:50%", "\tline:90%"} {
		cues, err := ParseSRT(strings.NewReader("00:00:01,000 --> 00:00:02,000" + suffix + "\nVisible\n"))
		if err != nil || len(cues) != 1 || cues[0].Start != time.Second || cues[0].End != 2*time.Second || cues[0].Text != "Visible" {
			t.Fatalf("%q: %+v %v", suffix, cues, err)
		}
	}
	for _, line := range []string{"00:00:01,000 X1:1 --> 00:00:02,000", "00:00:01,000 --> 00:00:02,000junk", "00:00:01,000 --> junk 00:00:02,000"} {
		if _, err := ParseSRT(strings.NewReader(line + "\nText")); err == nil {
			t.Fatalf("accepted %q", line)
		}
	}
}
