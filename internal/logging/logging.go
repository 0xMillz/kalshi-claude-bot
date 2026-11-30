// Package logging builds the bot's logger, including a console handler meant
// to be read by a person rather than parsed.
package logging

import (
	"log/slog"
	"os"

	"golang.org/x/term"
)

const (
	FormatAuto   = "auto"
	FormatPretty = "pretty"
	FormatText   = "text"
	FormatJSON   = "json"
)

// New returns a logger writing to f. FormatAuto picks the pretty handler when
// f is a terminal and logfmt otherwise, so redirected output stays parseable.
func New(f *os.File, format string, level slog.Leveler) *slog.Logger {
	fd := int(f.Fd())
	tty := term.IsTerminal(fd)
	if format == FormatAuto {
		format = FormatText
		if tty {
			format = FormatPretty
		}
	}
	opts := &slog.HandlerOptions{Level: level}
	switch format {
	case FormatJSON:
		return slog.New(slog.NewJSONHandler(f, opts))
	case FormatText:
		return slog.New(slog.NewTextHandler(f, opts))
	}
	return slog.New(NewPrettyHandler(f, PrettyOptions{
		Level: level,
		Color: tty && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb",
		Width: func() int {
			w, _, err := term.GetSize(fd)
			if err != nil {
				return 0
			}
			return w
		},
	}))
}
