package logging

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var ansi = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func render(t *testing.T, opts PrettyOptions, width int, log func(*slog.Logger)) string {
	t.Helper()
	var buf bytes.Buffer
	opts.Width = func() int { return width }
	log(slog.New(NewPrettyHandler(&buf, opts)))
	return buf.String()
}

// record bypasses the logger so the timestamp is fixed.
func record(h slog.Handler, level slog.Level, msg string, args ...any) {
	r := slog.NewRecord(time.Date(2026, 11, 29, 23, 59, 40, 0, time.Local), level, msg, 0)
	r.Add(args...)
	_ = h.Handle(context.Background(), r)
}

const reasoning = "Arnaboldi faces Krutykh in a Challenger R32 on hard court. Krutykh is a clay specialist, so the ranking gap is partly offset."

func TestPrettyLayout(t *testing.T) {
	var buf bytes.Buffer
	// Width reports the terminal's columns; one is held back as a margin.
	h := NewPrettyHandler(&buf, PrettyOptions{Width: func() int { return 61 }})
	record(h, slog.LevelInfo, "forecast",
		"ticker", "KXATPCHALLENGERMATCH-26NOV30KRUARN-ARN", "probability", 0.35,
		"settlement_risk", "low", "reasoning", reasoning, "web_searches", 2)
	record(h, slog.LevelWarn, "forecast failed", "ticker", "KXFOO-26")
	record(h, slog.LevelError, "cycle failed", "error", errors.New("scan markets: timeout"))

	want := strings.Join([]string{
		"23:59:40 INFO  forecast",
		"         ticker=KXATPCHALLENGERMATCH-26NOV30KRUARN-ARN",
		"         probability=0.35  settlement_risk=low",
		"         web_searches=2",
		"         reasoning: Arnaboldi faces Krutykh in a Challenger",
		"           R32 on hard court. Krutykh is a clay specialist,",
		"           so the ranking gap is partly offset.",
		"23:59:40 WARN  forecast failed  ticker=KXFOO-26",
		`23:59:40 ERROR cycle failed  error="scan markets: timeout"`,
		"",
	}, "\n")
	if got := buf.String(); got != want {
		t.Errorf("layout mismatch\n got:\n%s\nwant:\n%s", got, want)
	}
}

func TestPrettyWrapsToWidth(t *testing.T) {
	for _, width := range []int{45, 72, 100, 200} {
		out := render(t, PrettyOptions{}, width, func(l *slog.Logger) {
			l.Info("starting in DRY RUN mode: orders are logged, never sent",
				"kalshi_env", "production", "model", "claude-sonnet-5-5", "bankroll_usd", 100.0,
				"min_edge", 0.05, "poll_interval", 5*time.Minute, "reasoning", reasoning)
		})
		limit := min(width-1, maxWidth)
		for _, line := range strings.Split(out, "\n") {
			if n := utf8.RuneCountInString(line); n > limit {
				t.Errorf("width %d: line is %d columns, limit %d: %q", width, n, limit, line)
			}
		}
	}
}

func TestPrettyColorDoesNotChangeLayout(t *testing.T) {
	log := func(l *slog.Logger) {
		l.Warn("market scan hit the limit; older markets were not considered", "limit", 10000, "reasoning", reasoning)
	}
	plain := render(t, PrettyOptions{}, 60, log)
	colored := render(t, PrettyOptions{Color: true}, 60, log)
	if !strings.Contains(colored, styleYellow+"WARN ") {
		t.Errorf("level is not coloured: %q", colored)
	}
	// Timestamps differ between the two runs only if the second ticks over.
	stripTime := func(s string) string { return s[len("15:04:05"):] }
	if got := ansi.ReplaceAllString(colored, ""); stripTime(got) != stripTime(plain) {
		t.Errorf("colour changed the layout\n got:\n%s\nwant:\n%s", got, plain)
	}
}

func TestPrettyCountsAreSortedLargestFirst(t *testing.T) {
	out := render(t, PrettyOptions{}, 100, func(l *slog.Logger) {
		l.Info("no markets passed the filters", "skipped_by_reason",
			map[string]int{"low_volume": 59, "one_sided_quote": 9682, "wide_spread": 62, "inactive": 59})
	})
	want := "skipped_by_reason: one_sided_quote=9682 wide_spread=62 inactive=59 low_volume=59"
	if !strings.Contains(out, want) {
		t.Errorf("got %q, want it to contain %q", out, want)
	}
}

func TestPrettyLevelGroupsAndAttrs(t *testing.T) {
	out := render(t, PrettyOptions{Level: slog.LevelWarn}, 130, func(l *slog.Logger) {
		l.Info("hidden")
		l.With("component", "kalshi").WithGroup("http").Warn("retrying",
			"status", 429, slog.Group("wait", "ms", 250), "note", "", "path", "a b")
	})
	if strings.Contains(out, "hidden") {
		t.Errorf("record below the minimum level was written: %q", out)
	}
	want := `WARN  retrying  component=kalshi  http.status=429  http.wait.ms=250  http.note=""  http.path="a b"`
	if !strings.Contains(out, want) {
		t.Errorf("got %q, want it to contain %q", out, want)
	}
}
