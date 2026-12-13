//go:build compat

// Package compat checks that the last release and the working tree can share
// one state directory, as worktrees pinned to different versions do.
package compat

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// schedules name the binary for each step: o for the last release, n for the working tree. While
// the release has an older SessionFormat, it leaves alone the sessions that the working tree saved.
var schedules = []string{
	"ooooooo", // everything on the release, then an upgrade
	"ononono", // the working tree folds what the release logged
	"nononon", // the release folds what the working tree logged
	"onnoonn", // the binaries take turns on the same sessions
}

// compatibleChanges lists stored fields, as "<kind> <field>:<type>", and kinds, as "<kind>", that an
// older binary handles without a format bump. Each maps to the reason.
var compatibleChanges = map[string]string{}

// The mixed runs end with the same sessions on the server as the working tree
// alone delivers.
func TestMixedVersions(t *testing.T) {
	bins := binaries(t)
	ref := runScenario(t, bins, "nnnnnnn", true)
	checkReference(t, ref)
	old := runScenario(t, bins, "ooooooo", false)
	known := pathsOf(t, old.report)
	delete(known, "cli_version") // names the binary that last sent the session, which differs by schedule
	t.Logf("comparing the %d payload fields the release sends", len(known))

	t.Logf("release kinds: %v\nworking tree kinds: %v", keys(old.shapes), keys(ref.shapes))
	t.Run("stored formats", func(t *testing.T) { checkStoredFormats(t, old.shapes, ref.shapes) })
	for _, sched := range schedules {
		t.Run(sched, func(t *testing.T) {
			got := runScenario(t, bins, sched, true)
			compareSessions(t, got.server, ref.server, func(path string) bool { return known[path] })
		})
	}
}

// checkReference checks the working tree's own run against what the scenario
// did, so the mixed runs aren't compared with a run that's wrong itself.
func checkReference(t *testing.T, o outcome) {
	t.Helper()
	s := summarize(o.server)
	if got := keys(s); strings.Join(got, ",") != "s1,s2,s3,s4" {
		t.Fatalf("sessions on the server: %v, want s1, s2, s3 and s4", got)
	}
	for id, want := range map[string]string{"s1": "Write,Edit", "s2": "Bash", "s3": "", "s4": "Write,Bash"} {
		if got := strings.Join(s[id].Tools, ","); got != want {
			t.Errorf("%s tools = %s, want %s", id, got, want)
		}
	}
	for id, want := range map[string]string{"s1": "add Hello,add Bye", "s2": "generate b.go", "s3": "what does Bye return?", "s4": "add c.go"} {
		if got := strings.Join(s[id].Turns, ","); got != want {
			t.Errorf("%s turns = %s, want %s", id, got, want)
		}
	}
	for id, want := range map[string]int{"s1": 7, "s2": 2, "s3": 0, "s4": 2} {
		if got := s[id].Lines; got != want {
			t.Errorf("%s: %d lines attributed, want %d", id, got, want)
		}
	}
	// s3 is a fork of s1: its transcript's copy of s1's responses isn't counted.
	for id, want := range map[string]int64{"s1": 30, "s2": 100, "s3": 1000, "s4": 10} {
		if got := s[id].OutputTokens; got != want {
			t.Errorf("%s: %d output tokens, want %d", id, got, want)
		}
	}
	if t.Failed() {
		data, _ := json.MarshalIndent(o.server, "", "  ")
		t.Logf("the working tree's own run delivered:\n%s", data)
	}
}

// A session continued after the working tree set its damaged file aside stays unsent, whichever
// binary handles its later events, so the server keeps the whole session.
func TestPartialSessionStaysUnsent(t *testing.T) {
	bins := binaries(t)
	for _, later := range []byte{'o', 'n'} {
		t.Run(string(later), func(t *testing.T) {
			w := newWorld(t, bins)
			w.bin = bins['n']
			transcript := filepath.Join(w.root, "transcripts", "s1.jsonl")
			w.hook("s1", map[string]any{"hook_event_name": "SessionStart", "source": "startup", "model": "claude-test", "transcript_path": transcript})
			w.hook("s1", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "add Hello"})
			w.writeFile(transcript, usageLine("m1", 10))
			w.agentWrites("s1", w.repo, "a.go", "package app\n\nfunc Hello() string {\n\treturn \"hello\"\n}\n")
			w.hook("s1", map[string]any{"hook_event_name": "Stop", "last_assistant_message": "Added Hello."})
			w.process()
			delivered := w.ingest.session("s1")
			if delivered == nil {
				t.Fatal("s1 wasn't delivered before its file was damaged")
			}

			w.writeFile(filepath.Join(w.stateDir(), "sessions", "s1.json"), `{"id":"s1","turns":[`)
			w.hook("s1", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "add Bye"})
			w.agentEdits("s1", w.repo, "a.go", "func Bye() string {\n\treturn \"bye\"\n}\n")
			w.hook("s1", map[string]any{"hook_event_name": "Stop", "last_assistant_message": "Added Bye."})
			w.process()

			w.bin = bins[later]
			w.hook("s1", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "add Hi"})
			w.agentEdits("s1", w.repo, "a.go", "func Hi() string {\n\treturn \"hi\"\n}\n")
			w.hook("s1", map[string]any{"hook_event_name": "Stop", "last_assistant_message": "Added Hi."})
			w.hook("s1", map[string]any{"hook_event_name": "SessionEnd", "reason": "other"})
			w.process()

			w.bin = bins['n']
			w.git(w.repo, "add", "a.go")
			w.git(w.repo, "commit", "-q", "-m", "Add Hello, Bye and Hi")
			w.git(w.repo, "update-ref", "refs/remotes/origin/main", "HEAD")
			w.process()
			w.checkErrorsLog("session_file_set_aside")
			if m, _ := filepath.Glob(filepath.Join(w.stateDir(), "sessions", "*.corrupt")); len(m) == 0 {
				t.Error("the damaged session file wasn't set aside")
			}
			if got := w.ingest.session("s1"); !bytes.Equal(got, delivered) {
				t.Errorf("the server's s1 changed after its file was damaged:\n%s\nwas:\n%s", got, delivered)
			}
			stored, err := os.ReadFile(filepath.Join(w.stateDir(), "sessions", "s1.json"))
			if err != nil || !bytes.Contains(stored, []byte(`"add Bye"`)) || !bytes.Contains(stored, []byte(`"add Hi"`)) {
				t.Errorf("the partial s1 lost turns: %v\n%s", err, stored)
			}
		})
	}
}

// --- binaries ------------------------------------------------------------------

var (
	buildOnce sync.Once
	buildDir  string
	built     map[byte]string
	buildErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if buildDir != "" {
		os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

// binaries builds the working tree and $COMPAT_FROM, or else the newest stable tag
// before HEAD, so a release commit is compared with the release before it.
func binaries(t *testing.T) map[byte]string {
	t.Helper()
	buildOnce.Do(func() {
		root, err := filepath.Abs("..")
		if err != nil {
			buildErr = err
			return
		}
		dir, err := os.MkdirTemp("", "swarmia-compat-")
		if err != nil {
			buildErr = err
			return
		}
		buildDir = dir
		ref := os.Getenv("COMPAT_FROM")
		if ref == "" {
			out, err := exec.Command("git", "-C", root, "describe", "--tags", "--abbrev=0", "--match", "v[0-9]*", "--exclude", "*-*", "HEAD^").Output()
			if err != nil {
				buildErr = fmt.Errorf("finding the last release (fetch tags, or set COMPAT_FROM): %w", err)
				return
			}
			ref = strings.TrimSpace(string(out))
		}
		if out, err := exec.Command("git", "-C", root, "rev-parse", "--verify", "--quiet", ref+"^{commit}").Output(); err != nil {
			buildErr = fmt.Errorf("%s isn't a commit in this clone: %v\n%s", ref, err, out)
			return
		}
		src := filepath.Join(dir, "src")
		if err := os.MkdirAll(src, 0o755); err != nil {
			buildErr = err
			return
		}
		archive := exec.Command("sh", "-c", `git -C "$1" archive "$2" | tar -x -C "$3"`, "sh", root, ref, src)
		if out, err := archive.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("extracting %s: %v\n%s", ref, err, out)
			return
		}
		built = map[byte]string{'o': filepath.Join(dir, "old"), 'n': filepath.Join(dir, "new")}
		for _, b := range []struct{ src, out, version string }{{src, built['o'], ref}, {root, built['n'], "compat"}} {
			cmd := exec.Command("go", "build", "-ldflags", "-X github.com/swarmia/swarmia-cli/cmd.version="+b.version, "-o", b.out, ".")
			cmd.Dir = b.src
			if out, err := cmd.CombinedOutput(); err != nil {
				buildErr = fmt.Errorf("building %s: %v\n%s", b.version, err, out)
				return
			}
		}
		fmt.Fprintf(os.Stderr, "compat: comparing %s with the working tree\n", ref)
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return built
}

// --- the scenario ----------------------------------------------------------------

// outcome is what a run of the scenario left.
type outcome struct {
	server map[string]any // the last payload of each session the server got, canonical
	report []byte         // report --json by the binary of the last step
	shapes shapes         // every stored file's fields, over all steps
}

// runScenario runs the sessions, each step on the binary sched names. With
// final, the working tree then processes once more, as after an upgrade.
func runScenario(t *testing.T, bins map[byte]string, sched string, final bool) outcome {
	t.Helper()
	w := newWorld(t, bins)
	transcripts := filepath.Join(w.root, "transcripts")
	t1, t2, t3, t4 := filepath.Join(transcripts, "s1.jsonl"), filepath.Join(transcripts, "s2.jsonl"), filepath.Join(transcripts, "s3.jsonl"), filepath.Join(transcripts, "s4.jsonl")
	wt := filepath.Join(w.root, "wt")
	w.git(w.repo, "worktree", "add", "-q", wt, "-b", "feature")

	// A hook step leaves the Stop and SessionEnd of the turns it starts to a later step, because they
	// can start a background run. The process step after it, often on the other binary, folds them.
	steps := []func(){
		// s1 writes a.go.
		func() {
			w.hook("s1", map[string]any{"hook_event_name": "SessionStart", "source": "startup", "model": "claude-test", "transcript_path": t1})
			w.hook("s1", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "add Hello"})
			w.writeFile(t1, usageLine("m1", 10))
			w.agentWrites("s1", w.repo, "a.go", "package app\n\nfunc Hello() string {\n\treturn \"hello\"\n}\n")
		},
		w.process,
		// s1's turn ends, and the developer commits a.go. s2 writes b.go with a shell command, and s4
		// writes c.go in another worktree of the clone.
		func() {
			w.hook("s1", map[string]any{"hook_event_name": "Stop", "last_assistant_message": "Added Hello."})
			w.git(w.repo, "add", "a.go")
			w.git(w.repo, "commit", "-q", "-m", "Add Hello")
			w.hook("s2", map[string]any{"hook_event_name": "SessionStart", "source": "startup", "model": "claude-test", "transcript_path": t2})
			w.hook("s2", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "generate b.go"})
			w.writeFile(t2, usageLine("m2", 100))
			w.shell("s2", w.repo, "./gen.sh > b.go", func() {
				w.writeFile(filepath.Join(w.repo, "b.go"), "package app\n\nvar Generated = \"by the script\"\n")
			})

			w.hookIn(wt, "s4", map[string]any{"hook_event_name": "SessionStart", "source": "startup", "model": "claude-test", "transcript_path": t4})
			w.hookIn(wt, "s4", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "add c.go"})
			w.writeFile(t4, usageLine("m5", 10))
			w.agentWrites("s4", wt, "c.go", "package app\n\nconst Feature = \"on\"\n")
			// A change in another worktree than the agent's is logged at format 2.
			w.shell("s4", wt, "cd "+w.repo+" && ./notes.sh > notes.txt", func() {
				w.writeFile(filepath.Join(w.repo, "notes.txt"), "feature notes\n")
			})
			w.git(wt, "add", "c.go")
			w.git(wt, "commit", "-q", "-m", "Add Feature")
		},
		w.process,
		// s2 and s4 end, and the developer commits b.go. s1 is resumed and edits a.go, then is forked
		// as s3, which only answers a question.
		func() {
			w.hook("s2", map[string]any{"hook_event_name": "Stop", "last_assistant_message": "Generated b.go."})
			w.hook("s2", map[string]any{"hook_event_name": "SessionEnd", "reason": "other"})
			w.hookIn(wt, "s4", map[string]any{"hook_event_name": "Stop", "last_assistant_message": "Added c.go."})
			w.hookIn(wt, "s4", map[string]any{"hook_event_name": "SessionEnd", "reason": "other"})
			w.git(w.repo, "add", "b.go")
			w.git(w.repo, "commit", "-q", "-m", "Generate b.go")
			w.hook("s1", map[string]any{"hook_event_name": "SessionStart", "source": "resume", "model": "claude-test", "transcript_path": t1})
			w.hook("s1", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "add Bye"})
			w.appendFile(t1, usageLine("m3", 20))
			w.agentEdits("s1", w.repo, "a.go", "func Bye() string {\n\treturn \"bye\"\n}\n")

			// The fork's transcript starts with a copy of s1's, with s1's timestamps. Session starts are
			// logged to the second, so s3 has to start a second after s1's last response.
			time.Sleep(1100 * time.Millisecond)
			parent, err := os.ReadFile(t1)
			if err != nil {
				t.Fatal(err)
			}
			w.hook("s3", map[string]any{"hook_event_name": "SessionStart", "source": "resume", "model": "claude-test", "transcript_path": t3})
			w.hook("s3", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "what does Bye return?"})
			w.writeFile(t3, string(parent)+usageLine("m4", 1000))
		},
		w.process,
		// s1 and s3 end.
		func() {
			w.hook("s1", map[string]any{"hook_event_name": "Stop", "last_assistant_message": "Added Bye."})
			w.hook("s1", map[string]any{"hook_event_name": "SessionEnd", "reason": "other"})
			w.hook("s3", map[string]any{"hook_event_name": "Stop", "last_assistant_message": "It returns bye."})
			w.hook("s3", map[string]any{"hook_event_name": "SessionEnd", "reason": "other"})
		},
	}
	if len(sched) != len(steps) {
		t.Fatalf("schedule %q has %d steps, want %d", sched, len(sched), len(steps))
	}
	for i, step := range steps {
		w.bin = bins[sched[i]]
		step()
		w.shapes.add(t, w.stateDir(), w.root)
	}

	w.git(w.repo, "add", "a.go")
	w.git(w.repo, "commit", "-q", "-m", "Add Bye")
	w.git(w.repo, "merge", "-q", "--no-edit", "feature")
	w.git(w.repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	o := outcome{report: []byte(w.swarmia(w.repo, nil, "report", "--json", "--limit", "0")), shapes: w.shapes}
	if final {
		w.bin = bins['n']
		w.process()
	}
	w.checkErrorsLog()
	w.ingest.checkNothingLost(t)
	o.server = w.ingest.canonical(t, w.root, w.subjects())
	return o
}

func usageLine(id string, outputTokens int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"requestId":"r-%s","message":{"id":%q,"model":"claude-test","usage":{"input_tokens":1,"output_tokens":%d}}}`+"\n",
		time.Now().UTC().Format(time.RFC3339Nano), id, id, outputTokens)
}

// --- the developer's machine ------------------------------------------------------

type world struct {
	t      *testing.T
	root   string
	repo   string
	state  string
	env    []string
	bins   map[byte]string
	bin    string // the binary running the current step
	ingest *ingest
	shapes shapes
}

func newWorld(t *testing.T, bins map[byte]string) *world {
	t.Helper()
	// The CLI redacts a long random-looking path segment out of a command before it masks the
	// command's paths, so the run's paths have only short segments.
	dir, err := os.MkdirTemp("/tmp", "compat-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, root: root, repo: filepath.Join(root, "repo"), state: filepath.Join(root, "state"),
		bins: bins, ingest: newIngest(t), shapes: shapes{}}
	home := filepath.Join(root, "home")
	w.env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"TMPDIR=" + os.TempDir(),
		"CLAUDE_CONFIG_DIR=" + filepath.Join(home, ".claude"),
		"CODEX_HOME=" + filepath.Join(home, ".codex"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"SWARMIA_STATE_DIR=" + w.state,
		"SWARMIA_ENDPOINT=" + w.ingest.srv.URL,
		"SWARMIA_TOKEN=swm_cli_" + strings.Repeat("0123456789abcdef", 4),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"CONDUCTOR_SESSION_ID=compat", // so that log-hook records agent_wrapper
	}
	for _, d := range []string{w.repo, home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w.git(w.repo, "init", "-q", "-b", "main")
	w.git(w.repo, "config", "user.name", "Dev")
	w.git(w.repo, "config", "user.email", "dev@example.com")
	w.git(w.repo, "remote", "add", "origin", "https://github.com/acme/app.git")
	w.git(w.repo, "commit", "-q", "--allow-empty", "-m", "init")
	return w
}

// agentWrites logs a Write of file in the worktree dir and writes it.
func (w *world) agentWrites(session, dir, file, content string) {
	path := filepath.Join(dir, file)
	w.writeFile(path, content)
	w.hookIn(dir, session, map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Write", "tool_use_id": "toolu_" + session + file,
		"tool_input": map[string]any{"file_path": path, "content": content}, "tool_response": map[string]any{"type": "create"}})
}

// agentEdits logs an Edit that appends added to file, and makes it.
func (w *world) agentEdits(session, dir, file, added string) {
	path := filepath.Join(dir, file)
	old, err := os.ReadFile(path)
	if err != nil {
		w.t.Fatal(err)
	}
	lines := strings.SplitAfter(strings.TrimRight(string(old), "\n"), "\n")
	last := lines[len(lines)-1]
	w.writeFile(path, string(old)+"\n"+added)
	w.hookIn(dir, session, map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Edit", "tool_use_id": "toolu_" + session + file + added,
		"tool_input": map[string]any{"file_path": path, "old_string": last, "new_string": last + "\n\n" + strings.TrimRight(added, "\n")}})
}

// shell logs a Bash call in dir around effect, what the command does.
func (w *world) shell(session, dir, command string, effect func()) {
	event := func(name string) map[string]any {
		e := map[string]any{"hook_event_name": name, "tool_name": "Bash", "tool_use_id": "toolu_" + session + "bash",
			"tool_input": map[string]any{"command": command}}
		if name == "PostToolUse" {
			e["tool_response"] = map[string]any{"stdout": "", "stderr": "", "interrupted": false}
		}
		return e
	}
	w.hookIn(dir, session, event("PreToolUse"))
	time.Sleep(10 * time.Millisecond) // distinct mtimes on coarse filesystems
	effect()
	w.hookIn(dir, session, event("PostToolUse"))
}

func (w *world) hook(session string, event map[string]any) { w.hookIn(w.repo, session, event) }

// hookIn runs log-hook with a Claude Code event from an agent started in dir,
// then waits for the background run it may have started, so each step's binary
// does all of the step's work.
func (w *world) hookIn(dir, session string, event map[string]any) {
	w.t.Helper()
	event["session_id"] = session
	event["cwd"] = dir
	data, _ := json.Marshal(event)
	w.swarmia(dir, data, "log-hook")
	// A Stop or SessionEnd hook may start a background run, which removes the records it folds
	// from the log, so the log is read before waiting for it.
	w.shapes.add(w.t, w.stateDir(), w.root)
	w.waitForBackgroundRuns()
}

func (w *world) process() {
	w.t.Helper()
	w.swarmia(w.repo, nil, "process")
}

func (w *world) swarmia(dir string, stdin []byte, args ...string) string {
	w.t.Helper()
	cmd := exec.Command(w.bin, args...)
	cmd.Dir = dir
	cmd.Env = append(append([]string{}, w.env...), "CLAUDE_PROJECT_DIR="+dir)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		w.t.Fatalf("%s %v: %v\n%s", filepath.Base(w.bin), args, err, stderr.String())
	}
	if stderr.Len() > 0 && args[0] == "log-hook" {
		w.t.Errorf("%s log-hook wrote to stderr: %s", filepath.Base(w.bin), stderr.String())
	}
	return stdout.String()
}

// waitForBackgroundRuns waits for the detached `process --background` runs on
// this scenario's state, which only their command line identifies.
func (w *world) waitForBackgroundRuns() {
	w.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := exec.Command("pgrep", "-f", "process --background --file "+regexp.QuoteMeta(w.state)).Run()
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
			return // exit status 1: nothing matches
		} else if err != nil {
			w.t.Fatalf("pgrep: %v", err)
		}
		if time.Now().After(deadline) {
			w.t.Fatal("a background process run didn't finish in 30s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// checkErrorsLog fails on entries in errors.log with a code other than allowed. An entry's first
// line starts with its time, command, CLI version and "code:"; its other lines start with a tab.
func (w *world) checkErrorsLog(allowed ...string) {
	w.t.Helper()
	data, err := os.ReadFile(filepath.Join(w.stateDir(), "errors.log"))
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "\t") {
			continue
		}
		if f := strings.Fields(line); len(f) < 4 || !slices.Contains(allowed, strings.TrimSuffix(f[3], ":")) {
			w.t.Errorf("errors.log:\n%s", data)
			return
		}
	}
}

// stateDir is the clone's directory in the state directory.
func (w *world) stateDir() string {
	w.t.Helper()
	dirs, _ := filepath.Glob(filepath.Join(w.state, "repos", "*"))
	if len(dirs) != 1 {
		w.t.Fatalf("repository state directories: %v, want one", dirs)
	}
	return dirs[0]
}

// subjects maps each commit's SHA to its subject, which names it the same way
// in every run.
func (w *world) subjects() map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(w.git(w.repo, "log", "--all", "--format=%H %s"), "\n") {
		sha, subject, _ := strings.Cut(l, " ")
		out[sha] = "commit: " + subject
	}
	return out
}

func (w *world) git(dir string, args ...string) string {
	w.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = w.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (w *world) writeFile(path, content string) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) appendFile(path, content string) {
	w.t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		w.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		w.t.Fatal(err)
	}
}

// --- the server -------------------------------------------------------------------

// ingest keeps every payload of each session. Swarmia keeps the last one.
type ingest struct {
	srv *httptest.Server
	mu  sync.Mutex
	got map[string][]json.RawMessage
}

func newIngest(t *testing.T) *ingest {
	in := &ingest{got: map[string][]json.RawMessage{}}
	in.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			Sessions []json.RawMessage `json:"sessions"`
		}
		if err := json.NewDecoder(zr).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		in.mu.Lock()
		defer in.mu.Unlock()
		for _, s := range req.Sessions {
			var id struct {
				SessionID string `json:"session_id"`
			}
			json.Unmarshal(s, &id)
			in.got[id.SessionID] = append(in.got[id.SessionID], s)
		}
		// The notice makes the CLI write delivery.json, which every version shares.
		w.WriteHeader(http.StatusAccepted)
		w.Write([]byte(`{"upgrade":{"message":"a newer swarmia-cli is available"}}`))
	}))
	t.Cleanup(in.srv.Close)
	return in
}

func (in *ingest) session(id string) json.RawMessage {
	in.mu.Lock()
	defer in.mu.Unlock()
	if got := in.got[id]; len(got) > 0 {
		return got[len(got)-1]
	}
	return nil
}

// checkNothingLost fails if a payload lacks a turn or tool of an earlier one of its session, or has
// them in another order. Token and line counts can change when a newer binary corrects them.
func (in *ingest) checkNothingLost(t *testing.T) {
	t.Helper()
	in.mu.Lock()
	defer in.mu.Unlock()
	for id, payloads := range in.got {
		var prev timeline
		for i, raw := range payloads {
			cur := timelineOf(t, raw)
			if !isSubsequence(prev.turns, cur.turns) || !isSubsequence(prev.tools, cur.tools) {
				t.Errorf("%s: payload %d of %d lost or reordered turns or tools: %+v, was %+v", id, i+1, len(payloads), cur, prev)
			}
			prev = cur
		}
	}
}

// timeline identifies a payload's turns by their start and prompt, and its tools by their time and name.
type timeline struct{ turns, tools []string }

func timelineOf(t *testing.T, payload json.RawMessage) timeline {
	t.Helper()
	var p struct {
		Turns []struct {
			StartedAt string `json:"started_at"`
			Automatic bool   `json:"automatic"`
			Prompt    string `json:"prompt"`
		} `json:"turns"`
		Tools []struct {
			At   string `json:"at"`
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		t.Fatal(err)
	}
	var tl timeline
	for _, turn := range p.Turns {
		if !turn.Automatic {
			tl.turns = append(tl.turns, turn.StartedAt+" "+turn.Prompt)
		}
	}
	for _, tool := range p.Tools {
		tl.tools = append(tl.tools, tool.At+" "+tool.Name)
	}
	return tl
}

func isSubsequence(sub, all []string) bool {
	for _, x := range all {
		if len(sub) > 0 && sub[0] == x {
			sub = sub[1:]
		}
	}
	return len(sub) == 0
}

func (in *ingest) canonical(t *testing.T, root string, subjects map[string]string) map[string]any {
	in.mu.Lock()
	defer in.mu.Unlock()
	out := map[string]any{}
	for id, payloads := range in.got {
		raw := payloads[len(payloads)-1]
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		out[id] = canonical(v, root, subjects)
	}
	return out
}

// --- comparing payloads -----------------------------------------------------------

var (
	shaPattern   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	indexPattern = regexp.MustCompile(`\[\d+\]`)
)

// canonical makes a payload comparable across runs: the run's directory, commit SHAs and times
// are replaced, and arrays sorted, except turns and tools, which the API defines as ordered.
func canonical(v any, root string, subjects map[string]string) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, x := range v {
			out[k] = canonical(x, root, subjects)
			if list, ok := out[k].([]any); ok && k != "turns" && k != "tools" {
				sort.Slice(list, func(i, j int) bool {
					a, _ := json.Marshal(list[i])
					b, _ := json.Marshal(list[j])
					return string(a) < string(b)
				})
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = canonical(x, root, subjects)
		}
		return out
	case string:
		if s, ok := subjects[v]; ok && shaPattern.MatchString(v) {
			return s
		}
		if at, err := time.Parse(time.RFC3339Nano, v); err == nil {
			if at.IsZero() {
				return "<zero time>"
			}
			return "<time>"
		}
		return strings.ReplaceAll(v, root, "<root>")
	}
	return v
}

// leaves flattens v into its values by path, such as turns[0].prompt.
func leaves(v any, path string, out map[string]any) {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			p := k
			if path != "" {
				p = path + "." + k
			}
			leaves(x, p, out)
		}
	case []any:
		for i, x := range v {
			leaves(x, fmt.Sprintf("%s[%d]", path, i), out)
		}
	default:
		out[path] = v
	}
}

func unindexed(path string) string { return indexPattern.ReplaceAllString(path, "[]") }

// pathsOf lists the fields of the payloads in a report --json, without array
// indices.
func pathsOf(t *testing.T, report []byte) map[string]bool {
	t.Helper()
	var payloads []any
	if err := json.Unmarshal(report, &payloads); err != nil {
		t.Fatalf("the release's report --json: %v\n%s", err, report)
	}
	out := map[string]bool{}
	for _, p := range payloads {
		l := map[string]any{}
		leaves(p, "", l)
		for path := range l {
			out[unindexed(path)] = true
		}
	}
	if len(out) == 0 {
		t.Fatalf("the release's report --json has no payload fields:\n%s", report)
	}
	return out
}

// compareSessions reports the fields, among those compared, in which got's
// sessions differ from want's.
func compareSessions(t *testing.T, got, want map[string]any, compared func(path string) bool) {
	t.Helper()
	if g, w := keys(got), keys(want); strings.Join(g, ",") != strings.Join(w, ",") {
		t.Errorf("sessions on the server: %v, want %v", g, w)
	}
	for id := range want {
		lg, lw := map[string]any{}, map[string]any{}
		leaves(got[id], "", lg)
		leaves(want[id], "", lw)
		var diffs []string
		for p := range union(lg, lw) {
			if compared(unindexed(p)) && fmt.Sprint(lg[p]) != fmt.Sprint(lw[p]) {
				diffs = append(diffs, fmt.Sprintf("  %s: %v, want %v", p, lg[p], lw[p]))
			}
		}
		if len(diffs) > 0 {
			sort.Strings(diffs)
			t.Errorf("%s differs from the working tree's own run:\n%s", id, strings.Join(diffs, "\n"))
		}
	}
}

func union(a, b map[string]any) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// summary is what checkReference checks of a session.
type summary struct {
	Tools        []string
	Turns        []string // their prompts
	Lines        int
	OutputTokens int64
}

func summarize(server map[string]any) map[string]summary {
	out := map[string]summary{}
	for id, v := range server {
		out[id] = summaryOf(v)
	}
	return out
}

func summaryOf(v any) summary {
	data, _ := json.Marshal(v)
	var p struct {
		Turns []struct {
			Automatic bool   `json:"automatic"`
			Prompt    string `json:"prompt"`
		} `json:"turns"`
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
		Commits []struct {
			Lines []struct{ Start, End int } `json:"lines"`
		} `json:"commits"`
		Usage []struct {
			OutputTokens int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	json.Unmarshal(data, &p)
	var s summary
	for _, turn := range p.Turns {
		if !turn.Automatic {
			s.Turns = append(s.Turns, turn.Prompt)
		}
	}
	for _, tool := range p.Tools {
		s.Tools = append(s.Tools, tool.Name)
	}
	for _, c := range p.Commits {
		for _, l := range c.Lines {
			s.Lines += l.End - l.Start + 1
		}
	}
	for _, u := range p.Usage {
		s.OutputTokens += u.OutputTokens
	}
	return s
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// --- stored formats -------------------------------------------------------------

// shapes holds, for each kind of stored record, every field path with its JSON type. A kind is a
// file's path, with varying names replaced, and its format if it has one.
type shapes map[string]map[string]bool

// add records the shapes of the JSON files and log lines in stateDir.
func (s shapes) add(t *testing.T, stateDir, root string) {
	t.Helper()
	filepath.WalkDir(stateDir, func(path string, d os.DirEntry, err error) error {
		// A .tmp- file is one that a background run is still saving.
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".tmp-") {
			return nil
		}
		rel, _ := filepath.Rel(stateDir, path)
		kind := rel
		if dir := filepath.Dir(rel); dir != "." {
			kind = filepath.Join(dir, "*"+filepath.Ext(rel))
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		records := [][]byte{data}
		if strings.HasSuffix(rel, ".jsonl") {
			records = bytes.Split(data, []byte("\n"))
		}
		for _, rec := range records {
			var v any
			if json.Unmarshal(bytes.ReplaceAll(rec, []byte(root), []byte("<root>")), &v) != nil {
				continue
			}
			k := kind
			if m, ok := v.(map[string]any); ok {
				if f, ok := m["format"]; ok {
					k = fmt.Sprintf("%s format %v", kind, f)
				}
				// event is the agent's hook payload, copied as is. Its fields vary by event, and a
				// background run may fold some events before this reads the log.
				if _, ok := m["event"]; ok && strings.HasSuffix(rel, ".jsonl") {
					m["event"] = map[string]any{}
				}
			}
			if s[k] == nil {
				s[k] = map[string]bool{}
			}
			shapeOf(v, "", s[k])
		}
		return nil
	})
}

var (
	hexKey     = regexp.MustCompile(`^[0-9a-f]{16,}$`)
	versionKey = regexp.MustCompile(`^(v\d+\.\d+\.\d+.*|compat)$`)
)

// shapeOf adds v's field paths with their types. Keys that are hashes, paths or CLI versions
// count as one.
func shapeOf(v any, path string, out map[string]bool) {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			if hexKey.MatchString(k) || strings.HasPrefix(k, "<root>") || versionKey.MatchString(k) {
				k = "<key>"
			}
			p := k
			if path != "" {
				p = path + "." + k
			}
			shapeOf(x, p, out)
		}
	case []any:
		for _, x := range v {
			shapeOf(x, path+"[]", out)
		}
	default:
		out[fmt.Sprintf("%s:%T", path, v)] = true
	}
}

// checkStoredFormats fails if a kind of record gains or loses fields without a format change. An
// older binary drops fields it doesn't know when it rewrites a record, and may need the ones removed.
func checkStoredFormats(t *testing.T, old, cur shapes) {
	written := map[string]bool{}
	for kind := range cur {
		written[pathOf(kind)] = true
	}
	for _, kind := range keys(old) {
		if !written[pathOf(kind)] && compatibleChanges[kind] == "" {
			t.Errorf("%s: the working tree no longer writes it. Bump the format of what replaces it, or add an "+
				"entry to compatibleChanges if an older binary handles this.", kind)
		}
	}
	for _, kind := range keys(cur) {
		oldKind := kind
		if _, ok := old[kind]; !ok {
			// A file that gained a format field, or stopped being one object, is still read by an
			// older binary that doesn't check its format.
			oldKind = pathOf(kind)
			if _, ok := old[oldKind]; !ok {
				continue // a new kind, or a format the release doesn't write
			}
		}
		was := old[oldKind]
		t.Logf("comparing %s: %d fields", kind, len(cur[kind]))
		var diffs []string
		for f := range cur[kind] {
			if !was[f] && compatibleChanges[kind+" "+f] == "" {
				diffs = append(diffs, "  added "+f)
			}
		}
		for f := range was {
			if !cur[kind][f] && compatibleChanges[kind+" "+f] == "" {
				diffs = append(diffs, "  removed "+f)
			}
		}
		if len(diffs) > 0 {
			sort.Strings(diffs)
			t.Errorf("%s: the working tree stores different fields than the release writes as %s:\n%s\n"+
				"Bump the format, or add an entry to compatibleChanges if an older binary handles this.",
				kind, oldKind, strings.Join(diffs, "\n"))
		}
	}
}

// pathOf is the file path of a kind.
func pathOf(kind string) string {
	path, _, _ := strings.Cut(kind, " format ")
	return path
}
