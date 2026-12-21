package errlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setup(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	Setup(dir, "process", "v1.2.3")
	t0 := time.Date(2026, 1, 2, 15, 4, 5, 0, time.UTC)
	now = func() time.Time { return t0 }
	t.Cleanup(func() {
		Setup("", "", "")
		now = time.Now
	})
	return dir
}

func read(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestEntryFormat(t *testing.T) {
	dir := setup(t)
	Error("deliver_failed", "", errors.New("HTTP 503\nretry later"))
	Panic("panic_fold", "s1", "boom", []byte("goroutine 1 [running]:\nmain.f()\n"))

	want := "2026-01-02T15:04:05Z process v1.2.3 deliver_failed: HTTP 503\n" +
		"\tretry later\n" +
		"2026-01-02T15:04:05Z process v1.2.3 panic_fold session=s1: boom\n" +
		"\tgoroutine 1 [running]:\n" +
		"\tmain.f()\n"
	if got := read(t, dir); got != want {
		t.Errorf("log =\n%s\nwant\n%s", got, want)
	}
	if fi, err := os.Stat(Path(dir)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v; want 0600", fi.Mode().Perm(), err)
	}
}

func TestNothingIsWrittenWithoutSetup(t *testing.T) {
	dir := t.TempDir()
	Error("deliver_failed", "", errors.New("x"))
	Setup(dir+"/missing", "process", "v1")
	t.Cleanup(func() { Setup("", "", "") })
	Error("deliver_failed", "", errors.New("x"))
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("wrote %v, want nothing", entries)
	}
}

func TestLogIsCappedAndKeepsTheNewestEntries(t *testing.T) {
	dir := setup(t)
	stack := []byte(strings.Repeat("frame\n", 1500))
	t0 := now()
	for i := range 200 {
		now = func() time.Time { return t0.Add(time.Duration(i) * repeatWindow) }
		Panic("panic_fold", "", i, stack)
		if fi, err := os.Stat(Path(dir)); err != nil || fi.Size() > MaxSize {
			t.Fatalf("after %d entries: size %d, %v; want at most %d", i+1, fi.Size(), err, MaxSize)
		}
	}
	got := read(t, dir)
	if !isHeader([]byte(got)) {
		t.Errorf("log starts with %q, want an entry's header", got[:40])
	}
	if !strings.Contains(got, "panic_fold: 199\n") {
		t.Error("the newest entry is missing")
	}
	if strings.Contains(got, "panic_fold: 0\n") {
		t.Error("the oldest entry was kept")
	}
}

func TestCrashOutputTrimsTheLog(t *testing.T) {
	dir := setup(t)
	Error("deliver_failed", "", errors.New("HTTP 503"))
	crash := strings.Repeat("goroutine 1 [running]:\n", 3*MaxSize/23)
	if err := os.WriteFile(Path(dir), []byte(read(t, dir)+crash), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := CrashOutput(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if n := len(read(t, dir)); n > MaxSize/2 {
		t.Errorf("log is %d bytes after CrashOutput, want at most %d", n, MaxSize/2)
	}
}

func TestEntriesPerCodeAreCappedForADay(t *testing.T) {
	dir := setup(t)
	for i := range maxPerCode + 2 {
		Panic("panic_fold", fmt.Sprintf("s%d", i), "index out of range", nil)
	}
	Error("deliver_failed", "", errors.New("HTTP 503"))
	got := read(t, dir)
	if n := strings.Count(got, " panic_fold "); n != maxPerCode {
		t.Errorf("panic_fold logged %d times, want %d:\n%s", n, maxPerCode, got)
	}
	if !strings.Contains(got, " deliver_failed: HTTP 503") {
		t.Errorf("another code's entry is missing:\n%s", got)
	}
}

func TestRelativeStateDirKeepsMessagesAsIs(t *testing.T) {
	t.Chdir(t.TempDir())
	setup(t)
	Setup(".", "process", "v1.2.3")
	Error("session_file_set_aside", "", errors.New("moved sessions/a.json to sessions/a.corrupt"))
	if got := read(t, "."); !strings.HasSuffix(got, ": moved sessions/a.json to sessions/a.corrupt\n") {
		t.Errorf("entry = %q, want the message unchanged", got)
	}
}

func TestErrorLogIsntTheEventLog(t *testing.T) {
	if got := Dir(filepath.Join("state", FileName)); got != "" {
		t.Errorf("Dir of an event log named %s = %q, want \"\"", FileName, got)
	}
	if got := Dir(filepath.Join("state", "events.jsonl")); got != "state" {
		t.Errorf("Dir = %q, want state", got)
	}
}

func TestRecent(t *testing.T) {
	dir := setup(t)
	Error("deliver_failed", "", errors.New("old"))
	now = func() time.Time { return time.Date(2026, 1, 9, 0, 0, 0, 0, time.UTC) }
	Panic("panic_fold", "s1", "boom", []byte("2026-01-01T00:00:00Z looks like a header\n"))
	f, err := os.OpenFile(Path(dir), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("fatal error: concurrent map writes\n") // crash output
	f.Close()

	sum := Recent(dir, time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC))
	want := Summary{Count: 1, Latest: now(), Code: "panic_fold"}
	if sum != want {
		t.Errorf("Recent = %+v, want %+v", sum, want)
	}
	if sum := Recent(t.TempDir(), time.Time{}); sum.Count != 0 {
		t.Errorf("Recent without a log = %+v, want none", sum)
	}
}

func TestRepeatedEntryIsSkippedForADay(t *testing.T) {
	dir := setup(t)
	t0 := now()
	unreadable := errors.New("open a.json: permission denied")
	Error("session_file_unreadable", "", unreadable)
	Setup(dir, "report", "v1.2.4") // another command and version log the same failure
	Error("deliver_failed", "", errors.New("HTTP 503"))
	Error("session_file_unreadable", "", unreadable)
	Error("session_file_unreadable", "", errors.New("open b.json: permission denied"))
	Error("session_file_unreadable", "s1", unreadable)
	Error("unreadable", "", unreadable) // a code that ends another one
	got := read(t, dir)
	if n := strings.Count(got, "session_file_unreadable: open a.json"); n != 1 {
		t.Errorf("a.json logged %d times, want once:\n%s", n, got)
	}
	if !strings.Contains(got, "session_file_unreadable: open b.json") || !strings.Contains(got, "session=s1: open a.json") ||
		!strings.Contains(got, "v1.2.4 unreadable: open a.json") {
		t.Errorf("an entry with another message or session is missing:\n%s", got)
	}

	now = func() time.Time { return t0.Add(repeatWindow) }
	Error("session_file_unreadable", "", unreadable)
	if n := strings.Count(read(t, dir), "session_file_unreadable: open a.json"); n != 2 {
		t.Errorf("a.json logged %d times a day later, want twice", n)
	}
}

func TestHeaderFieldsCantBreakTheHeader(t *testing.T) {
	dir := setup(t)
	Panic("panic_fold", "a b\nc: d", "boom", nil)
	want := "2026-01-02T15:04:05Z process v1.2.3 panic_fold session=a_b_c__d: boom\n"
	if got := read(t, dir); got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
	if sum := Recent(dir, time.Time{}); sum.Code != "panic_fold" {
		t.Errorf("Recent code = %q, want panic_fold", sum.Code)
	}
}

func TestPathsInTheStateDirAreRelative(t *testing.T) {
	dir := setup(t)
	Error("session_file_unreadable", "", &os.PathError{Op: "open", Path: dir + "/sessions/a.json", Err: os.ErrPermission})
	Error("process_failed", "", errors.New("creating "+dir+": no space left"))
	Error("log_hook_failed", "", errors.New("opening /elsewhere/events.jsonl: denied"))

	want := "2026-01-02T15:04:05Z process v1.2.3 session_file_unreadable: open sessions/a.json: permission denied\n" +
		"2026-01-02T15:04:05Z process v1.2.3 process_failed: creating <state-dir>: no space left\n" +
		"2026-01-02T15:04:05Z process v1.2.3 log_hook_failed: opening /elsewhere/events.jsonl: denied\n"
	if got := read(t, dir); got != want {
		t.Errorf("log =\n%s\nwant\n%s", got, want)
	}
}

func TestEntries(t *testing.T) {
	dir := setup(t)
	Error("deliver_failed", "", errors.New("old"))
	now = func() time.Time { return time.Date(2026, 1, 9, 0, 0, 0, 0, time.UTC) }
	Error("process_failed", "", errors.New("first\nsecond"))
	Panic("panic_fold", "s1", "boom", []byte("2026-01-01T00:00:00Z looks like a header\n"))
	Error("deliver_failed", "", errors.New("HTTP 503"))

	got, crashed := Entries(dir, time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), 2)
	want := []Entry{
		{At: now(), Command: "process", Version: "v1.2.3", Code: "panic_fold", Session: "s1", Message: "boom"},
		{At: now(), Command: "process", Version: "v1.2.3", Code: "deliver_failed", Message: "HTTP 503"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) || crashed {
		t.Errorf("Entries = %+v, %v\nwant %+v", got, crashed, want)
	}
	if got, crashed := Entries(t.TempDir(), time.Time{}, 5); got != nil || crashed {
		t.Errorf("Entries without a log = %+v, %v, want none", got, crashed)
	}

	// Crash output is written without trimming the log, and has no header.
	f, err := os.OpenFile(Path(dir), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("fatal error: concurrent map writes\n\ngoroutine 1 [running]:\n\tmain.f(" + strings.Repeat("x", 2<<20) + ")\n")
	f.WriteString("2026-01-09T00:00:00Z process v1.2.3 process_failed: after the crash\n")
	f.Close()
	got, crashed = Entries(dir, time.Time{}, 1)
	if len(got) != 1 || got[0].Message != "after the crash" || !crashed {
		t.Errorf("after crash output: %+v, %v", got, crashed)
	}
}
