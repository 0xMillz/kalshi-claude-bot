package logging

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	defaultWidth = 100
	minWidth     = 40
	// Prose wrapped wider than this is harder to read than the same text
	// in a narrower column, however wide the terminal is.
	maxWidth = 120

	// Continuation lines start under the level column.
	indent     = 9
	hangIndent = indent + 2

	// A string longer than this that contains spaces is wrapped on its own
	// lines instead of being packed in with the short attributes.
	blockThreshold = 40
)

const (
	styleNone   = ""
	styleFaint  = "\x1b[2m"
	styleBold   = "\x1b[1m"
	styleGreen  = "\x1b[32m"
	styleYellow = "\x1b[33m"
	styleRed    = "\x1b[1;31m"
	styleReset  = "\x1b[0m"
)

type PrettyOptions struct {
	// Level is the minimum level logged; nil means Info.
	Level slog.Leveler
	Color bool
	// Width reports the terminal width in columns. Nil, or a result that is
	// not positive, falls back to a fixed width.
	Width func() int
}

// PrettyHandler writes each record as a short header line followed by its
// attributes, wrapped to the terminal width:
//
//	15:04:05 INFO  forecast
//	         ticker=KXEXAMPLE-26  probability=0.35  confidence=medium
//	         reasoning: Long values are wrapped on their own lines with a
//	           hanging indent.
type PrettyHandler struct {
	opts   PrettyOptions
	w      io.Writer
	mu     *sync.Mutex
	fields []field
	// prefix is the dot-joined path of open groups, with a trailing dot.
	prefix string
}

type field struct {
	key   string
	value slog.Value
}

func NewPrettyHandler(w io.Writer, opts PrettyOptions) *PrettyHandler {
	return &PrettyHandler{opts: opts, w: w, mu: &sync.Mutex{}}
}

func (h *PrettyHandler) Enabled(_ context.Context, level slog.Level) bool {
	minLevel := slog.LevelInfo
	if h.opts.Level != nil {
		minLevel = h.opts.Level.Level()
	}
	return level >= minLevel
}

func (h *PrettyHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	c := *h
	c.fields = slices.Clip(h.fields)
	for _, a := range attrs {
		c.fields = appendFields(c.fields, h.prefix, a)
	}
	return &c
}

func (h *PrettyHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.prefix += name + "."
	return &c
}

func (h *PrettyHandler) Handle(_ context.Context, r slog.Record) error {
	fields := slices.Clip(h.fields)
	r.Attrs(func(a slog.Attr) bool {
		fields = appendFields(fields, h.prefix, a)
		return true
	})

	var flow, blocks []entry
	flowWidth := 0
	for _, f := range fields {
		e := newEntry(f)
		if e.block {
			blocks = append(blocks, e)
			continue
		}
		flow = append(flow, e)
		flowWidth += 2 + e.width()
	}

	p := printer{color: h.opts.Color, width: h.width()}
	if !r.Time.IsZero() {
		p.put(styleFaint, r.Time.Format("15:04:05"))
		p.put(styleNone, " ")
	}
	label, style := levelLabel(r.Level)
	p.put(style, fmt.Sprintf("%-5s", label))
	p.put(styleNone, " ")
	p.words(styleBold, r.Message, p.col)

	lineStart := false
	if p.col+flowWidth > p.width {
		p.newline(indent)
		lineStart = true
	}
	for _, e := range flow {
		if !lineStart && p.col+2+e.width() > p.width {
			p.newline(indent)
			lineStart = true
		}
		if !lineStart {
			p.put(styleNone, "  ")
		}
		p.put(styleFaint, e.key+"=")
		p.put(styleNone, e.text)
		lineStart = false
	}
	for _, e := range blocks {
		p.newline(indent)
		p.put(styleFaint, e.key+":")
		p.put(styleNone, " ")
		for i, line := range strings.Split(e.text, "\n") {
			if i > 0 {
				p.newline(hangIndent)
			}
			p.words(styleNone, line, hangIndent)
		}
	}
	p.buf = append(p.buf, '\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := h.w.Write(p.buf)
	return err
}

func (h *PrettyHandler) width() int {
	w := 0
	if h.opts.Width != nil {
		w = h.opts.Width()
	}
	if w <= 0 {
		return defaultWidth
	}
	// A line that exactly fills the terminal wraps in some emulators.
	return min(max(w-1, minWidth), maxWidth)
}

func appendFields(dst []field, prefix string, a slog.Attr) []field {
	if a.Equal(slog.Attr{}) {
		return dst
	}
	v := a.Value.Resolve()
	if v.Kind() != slog.KindGroup {
		return append(dst, field{key: prefix + a.Key, value: v})
	}
	if a.Key != "" {
		prefix += a.Key + "."
	}
	for _, ga := range v.Group() {
		dst = appendFields(dst, prefix, ga)
	}
	return dst
}

func levelLabel(l slog.Level) (label, style string) {
	switch {
	case l >= slog.LevelError:
		style = styleRed
	case l >= slog.LevelWarn:
		style = styleYellow
	case l >= slog.LevelInfo:
		style = styleGreen
	default:
		style = styleFaint
	}
	return l.String(), style
}

type entry struct {
	key, text string
	block     bool
}

func (e entry) width() int {
	return utf8.RuneCountInString(e.key) + 1 + utf8.RuneCountInString(e.text)
}

func newEntry(f field) entry {
	e := entry{key: f.key}
	switch f.value.Kind() {
	case slog.KindString:
		e.text = f.value.String()
	case slog.KindAny:
		if counts, ok := f.value.Any().(map[string]int); ok {
			e.text, e.block = formatCounts(counts), true
			return e
		}
		e.text = fmt.Sprint(f.value.Any())
	default:
		e.text = f.value.String()
		return e
	}
	e.text = strings.TrimSpace(e.text)
	if strings.Contains(e.text, "\n") ||
		(utf8.RuneCountInString(e.text) > blockThreshold && strings.ContainsFunc(e.text, unicode.IsSpace)) {
		e.block = true
		return e
	}
	if needsQuote(e.text) {
		e.text = strconv.Quote(e.text)
	}
	return e
}

// formatCounts lists a tally largest first, which is the order a reader wants
// when asking where most of something went.
func formatCounts(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a, b))
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + strconv.Itoa(counts[k])
	}
	return strings.Join(parts, " ")
}

func needsQuote(s string) bool {
	if s == "" {
		return true
	}
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '"' || r == '=' || !unicode.IsPrint(r)
	})
}

// printer tracks the visible column separately from the bytes written, since
// colour escapes take no space on screen.
type printer struct {
	buf   []byte
	color bool
	width int
	col   int
}

func (p *printer) put(style, s string) {
	if s == "" {
		return
	}
	if p.color && style != styleNone {
		p.buf = append(p.buf, style...)
		p.buf = append(p.buf, s...)
		p.buf = append(p.buf, styleReset...)
	} else {
		p.buf = append(p.buf, s...)
	}
	p.col += utf8.RuneCountInString(s)
}

func (p *printer) newline(indent int) {
	p.buf = append(p.buf, '\n')
	p.buf = append(p.buf, strings.Repeat(" ", indent)...)
	p.col = indent
}

// words writes text from the current column, breaking between words and
// indenting continuation lines by hang. A word wider than the line is left
// whole.
func (p *printer) words(style, text string, hang int) {
	for i, w := range strings.Fields(text) {
		switch {
		case i == 0:
		case p.col+1+utf8.RuneCountInString(w) > p.width:
			p.newline(hang)
		default:
			p.put(styleNone, " ")
		}
		p.put(style, w)
	}
}
