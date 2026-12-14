// Package errlog keeps a small local log of what failed: errors.log in the
// state directory, next to the event log. It is for the developer to read,
// and nothing in it is sent anywhere.
//
// Each entry starts with a header line,
//
//	2026-01-02T15:04:05Z process v1.2.3 panic_fold session=abc: the message
//
// followed by the rest of a multi-line message and, for panics, the stack,
// each line indented with a tab. The header's fields are separated by spaces
// and end at the first ": ". The first four keep their order; later ones are
// key=value. A runtime crash in a background run is written as is, without a
// header (see CrashOutput).
//
// An entry whose code, session and first message line match an entry from
// the last repeatWindow is skipped, and so is an entry whose code already has
// maxPerCode entries in that window. A failure that recurs on every run, or
// hits every session, then doesn't push the other entries out of the capped log.
//
// Codes are fixed strings that never hold user data, so they can be counted
// without reading the messages. Paths in the state directory are written
// relative to it, but messages, panic values and stacks may still hold other
// local paths or session data: only codes are safe to send. Writing an entry
// never fails the caller: its errors are ignored.
package errlog

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/swarmia/swarmia-cli/internal/fslock"
)

// FileName is the error log's name in the state directory.
const FileName = "errors.log"

const (
	// MaxSize caps the log. An append that would pass it first drops the
	// oldest entries, keeping about half.
	MaxSize    = 1 << 20
	maxMessage = 4 << 10
	maxStack   = 16 << 10
	// repeatWindow is how long a repeated entry is skipped.
	repeatWindow = 24 * time.Hour
	maxPerCode   = 5
)

var (
	mu      sync.Mutex
	dir     string
	command string
	version string
	now     = time.Now // tests replace it
)

// Setup makes later entries go to the error log in stateDir, as written by
// cmd of the given swarmia-cli version. It does no I/O. Until it is called,
// and while stateDir doesn't exist, entries are dropped.
func Setup(stateDir, cmd, ver string) {
	mu.Lock()
	defer mu.Unlock()
	dir, command, version = stateDir, cmd, ver
}

// Path is the error log in stateDir.
func Path(stateDir string) string {
	return filepath.Join(stateDir, FileName)
}

// Dir is the directory of the error log next to the event log eventLog, or ""
// if the event log is itself named FileName: logging while holding its lock
// would wait on that lock forever.
func Dir(eventLog string) string {
	if filepath.Base(eventLog) == FileName {
		return ""
	}
	return filepath.Dir(eventLog)
}

// Error logs err under code. session may be "".
func Error(code, session string, err error) {
	if err == nil {
		return
	}
	writeEntry(code, session, err.Error(), nil)
}

// Panic logs a recovered panic value under code, with the stack of the
// goroutine that panicked (debug.Stack, called in the deferred function).
func Panic(code, session string, value any, stack []byte) {
	writeEntry(code, session, fmt.Sprint(value), stack)
}

func writeEntry(code, session, msg string, stack []byte) {
	mu.Lock()
	d, cmd, ver := dir, command, version
	mu.Unlock()
	if d == "" {
		return
	}
	defer func() { recover() }() // logging must never take the caller down
	at := now()
	entry := format(at, cmd, ver, code, session, relative(d, msg), stack)
	header, _, _ := bytes.Cut(entry, []byte("\n"))
	key := append([]byte(" "), bytes.SplitN(header, []byte(" "), 4)[3]...) // from the code on
	appendEntry(Path(d), entry, field(code), key, at)
}

// relative writes the paths in msg that are inside stateDir relative to it,
// and stateDir itself as <state-dir>, so the log doesn't repeat the user's
// home directory.
func relative(stateDir, msg string) string {
	if !filepath.IsAbs(stateDir) { // paths under a relative state directory are already relative
		return msg
	}
	stateDir = filepath.Clean(stateDir)
	msg = strings.ReplaceAll(msg, stateDir+string(filepath.Separator), "")
	return strings.ReplaceAll(msg, stateDir, "<state-dir>")
}

func format(at time.Time, cmd, ver, code, session, msg string, stack []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s %s %s", at.UTC().Format(time.RFC3339), field(cmd), field(ver), field(code))
	if session != "" {
		fmt.Fprintf(&b, " session=%s", field(session))
	}
	lines := strings.Split(strings.TrimRight(truncate(msg, maxMessage), "\n"), "\n")
	fmt.Fprintf(&b, ": %s\n", lines[0])
	for _, l := range lines[1:] {
		fmt.Fprintf(&b, "\t%s\n", l)
	}
	if len(stack) > 0 {
		for l := range strings.Lines(truncate(string(stack), maxStack)) {
			fmt.Fprintf(&b, "\t%s\n", strings.TrimSuffix(l, "\n"))
		}
	}
	return b.Bytes()
}

// field keeps a header field free of the space and ": " that separate them.
func field(s string) string {
	return strings.Map(func(r rune) rune {
		if r <= ' ' || r == ':' || r == 0x7f {
			return '_'
		}
		return r
	}, s)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// appendEntry appends entry in one write, under the log's file lock, which
// also guards trimming it. It skips entry if a header from repeatWindow before
// at ends with key, or if maxPerCode headers from that window have code.
func appendEntry(path string, entry []byte, code string, key []byte, at time.Time) {
	// Owner-only: panic values and stacks can hold data from agent sessions.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	unlock, err := fslock.Lock(f)
	if err != nil {
		return
	}
	defer unlock()
	fi, err := f.Stat()
	if err != nil {
		return
	}
	if fi.Size() > 0 {
		// Crash output is written without trimming, so the file can be larger than MaxSize.
		from := max(fi.Size()-MaxSize, 0)
		data := make([]byte, fi.Size()-from)
		if _, err := f.ReadAt(data, from); err != nil && err != io.EOF {
			return
		}
		sameCode := 0
		for line := range bytes.Lines(data) {
			ts, ok := headerTime(line)
			if !ok || at.Sub(ts) >= repeatWindow {
				continue
			}
			if bytes.HasSuffix(bytes.TrimSuffix(line, []byte("\n")), key) {
				return
			}
			if headerCode(line) == code {
				if sameCode++; sameCode >= maxPerCode {
					return
				}
			}
		}
	}
	if fi.Size()+int64(len(entry)) > MaxSize {
		trim(f, fi.Size())
	}
	f.Write(entry)
}

// trim keeps the newest entries that fit in half of MaxSize, starting at an
// entry's header, or else at a line.
func trim(f *os.File, size int64) {
	from := max(size-MaxSize/2, 0)
	tail := make([]byte, size-from)
	if _, err := f.ReadAt(tail, from); err != nil && err != io.EOF {
		return
	}
	start := 0
	if from > 0 { // tail starts inside a line
		start = len(tail)
		if n := bytes.IndexByte(tail, '\n'); n >= 0 {
			start = n + 1
		}
	}
	for i := start; i < len(tail); {
		if isHeader(tail[i:]) {
			start = i
			break
		}
		n := bytes.IndexByte(tail[i:], '\n')
		if n < 0 {
			break
		}
		i += n + 1
	}
	if f.Truncate(0) == nil {
		f.Write(tail[start:]) // O_APPEND: at the start of the emptied file
	}
}

// headerCode is the code of the entry whose header is line.
func headerCode(line []byte) string {
	header, _, _ := bytes.Cut(line, []byte(": "))
	fields := strings.Fields(string(header))
	if len(fields) < 4 {
		return ""
	}
	return fields[3]
}

// isHeader reports whether the line at the start of b begins an entry.
func isHeader(b []byte) bool {
	_, ok := headerTime(b)
	return ok
}

// headerTime is the time of the entry whose header starts b.
func headerTime(b []byte) (time.Time, bool) {
	ts, _, ok := bytes.Cut(b, []byte(" "))
	if !ok {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, string(ts))
	return at, err == nil
}

// CrashOutput opens the error log in stateDir for debug.SetCrashOutput, so a
// fatal runtime error that recover can't catch lands there too. The runtime
// writes without the lock, so CrashOutput trims the log first: otherwise a
// crash on every run would grow it past MaxSize. The caller closes it.
func CrashOutput(stateDir string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(Path(stateDir), os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if unlock, err := fslock.Lock(f); err == nil {
		if fi, err := f.Stat(); err == nil && fi.Size() > MaxSize {
			trim(f, fi.Size())
		}
		unlock()
	}
	return f, nil
}

// Summary describes the entries of the error log in stateDir logged since a
// given time.
type Summary struct {
	Count  int
	Latest time.Time
	// Code is the latest entry's code.
	Code string
}

// Recent summarizes the entries logged at or after since. A missing or
// unreadable log has none.
func Recent(stateDir string, since time.Time) Summary {
	var sum Summary
	f, err := os.Open(Path(stateDir))
	if err != nil {
		return sum
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), MaxSize)
	for sc.Scan() {
		line := sc.Bytes()
		at, ok := headerTime(line)
		if !ok || at.Before(since) {
			continue
		}
		code := headerCode(line)
		if code == "" {
			continue
		}
		sum.Count++
		if !at.Before(sum.Latest) {
			sum.Latest, sum.Code = at, code
		}
	}
	return sum
}

// Entry is what the header line of an error log entry holds.
type Entry struct {
	At      time.Time
	Command string
	Version string
	Code    string
	Session string // "" if the entry names none
	// Message is the first line of the message. It can name local paths and
	// network hosts.
	Message string
}

// Entries returns up to n of the newest entries logged at or after since,
// oldest first, and whether the log holds runtime crash output (see
// CrashOutput), which has no time. A missing or unreadable log has neither.
func Entries(stateDir string, since time.Time, n int) (entries []Entry, crashed bool) {
	data, err := os.ReadFile(Path(stateDir))
	if err != nil {
		return nil, false
	}
	for line := range bytes.Lines(data) {
		text := strings.TrimRight(string(line), "\r\n")
		if text == "" || text[0] == '\t' {
			continue // a message's or stack's continuation
		}
		e, ok := parseHeader(text)
		if !ok {
			crashed = true
			continue
		}
		if e.At.Before(since) {
			continue
		}
		if entries = append(entries, e); len(entries) > n {
			entries = entries[1:]
		}
	}
	return entries, crashed
}

func parseHeader(line string) (Entry, bool) {
	header, msg, _ := strings.Cut(line, ": ")
	fields := strings.Fields(header)
	if len(fields) < 4 {
		return Entry{}, false
	}
	at, err := time.Parse(time.RFC3339, fields[0])
	if err != nil {
		return Entry{}, false
	}
	e := Entry{At: at, Command: fields[1], Version: fields[2], Code: fields[3], Message: msg}
	for _, f := range fields[4:] {
		if s, ok := strings.CutPrefix(f, "session="); ok {
			e.Session = s
		}
	}
	return e, true
}
