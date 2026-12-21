package cmd

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

// styler colors text for a terminal, and leaves it plain for anything else or with $NO_COLOR.
type styler struct{ on bool }

func stylerFor(w io.Writer) styler {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" || runtime.GOOS == "windows" {
		return styler{}
	}
	f, ok := w.(*os.File)
	if !ok {
		return styler{}
	}
	fi, err := f.Stat()
	return styler{on: err == nil && fi.Mode()&os.ModeCharDevice != 0}
}

func (s styler) wrap(code, text string) string {
	if !s.on || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s styler) bold(t string) string   { return s.wrap("1", t) }
func (s styler) dim(t string) string    { return s.wrap("2", t) }
func (s styler) red(t string) string    { return s.wrap("31", t) }
func (s styler) green(t string) string  { return s.wrap("32", t) }
func (s styler) yellow(t string) string { return s.wrap("33", t) }

// status colors text by a check status.
func (s styler) status(status, t string) string {
	switch status {
	case checkOK:
		return s.green(t)
	case checkWarn:
		return s.yellow(t)
	case checkFail:
		return s.red(t)
	default:
		return s.dim(t)
	}
}

// mark is a check status: a colored symbol on a terminal, else the status in capitals.
func (s styler) mark(status string) string {
	if !s.on {
		return fmt.Sprintf("%-4s", strings.ToUpper(status))
	}
	sym := map[string]string{checkOK: "✓", checkWarn: "!", checkFail: "✗"}[status]
	if sym == "" {
		sym = "-"
	}
	return s.status(status, sym)
}
