package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/swarmia/swarmia-cli/internal/agent"
	"github.com/swarmia/swarmia-cli/internal/config"
	"github.com/swarmia/swarmia-cli/internal/deliver"
	"github.com/swarmia/swarmia-cli/internal/errlog"
	"github.com/swarmia/swarmia-cli/internal/events"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
	"github.com/swarmia/swarmia-cli/internal/report"
)

var (
	doctorJSON        bool
	doctorOffline     bool
	doctorAgentPrompt bool
	doctorFile        string
)

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check whether swarmia-cli works in this repository, and why not",
	Long: "doctor shows what swarmia-cli has been doing in this repository (or this\n" +
		"directory, outside one) and checks the environment it runs in:\n\n" +
		"  - the last process runs, delivery and its backoff, the event log, the\n" +
		"    stored sessions, and recent entries of the error log;\n" +
		"  - that each agent's hooks run a swarmia-cli that exists and works, and\n" +
		"    which version, that Codex trusts them, and that a session started in a\n" +
		"    subproject of a monorepo runs them too;\n" +
		"  - that the state directory is writable, its file locks work, and no one\n" +
		"    else can write to it, and whether the repository is on a slow or\n" +
		"    network filesystem;\n" +
		"  - that a token is configured, and that the endpoint answers through your\n" +
		"    proxy.\n\n" +
		"The token is masked, and no prompts or code are shown, but error messages\n" +
		"can name local paths and hosts: read the output before you paste it into a\n" +
		"support request. doctor runs none of the programs the hooks name, changes\n" +
		"nothing, and makes one network request, without the token (none with\n" +
		"--offline or without a token).\n\n" +
		"--agent-prompt prints a prompt to paste into your coding agent, which has it\n" +
		"run doctor and check what only the agent can see: where it was started, and\n" +
		"whether its own hooks fired.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		root := ""
		if repo, err := gitrepo.Find(projectDir()); err == nil {
			root = repo.Root
		}
		if doctorAgentPrompt {
			_, err := io.WriteString(out, agentPrompt(swarmiaCommand(root), version))
			return err
		}
		logPath, err := logPathFor(doctorFile)
		if err != nil {
			return err
		}
		d := diagnose(root, logPath, doctorOffline, time.Now())
		if doctorJSON {
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			return enc.Encode(d)
		}
		d.writeText(out, stylerFor(out))
		return nil
	},
}

func init() {
	doctorCmd.Flags().BoolVar(&doctorJSON, "json", false, "print the results as JSON")
	doctorCmd.Flags().BoolVar(&doctorOffline, "offline", false, "don't check that the endpoint answers")
	doctorCmd.Flags().BoolVar(&doctorAgentPrompt, "agent-prompt", false, "print a prompt that has your coding agent check its setup")
	doctorCmd.Flags().StringVar(&doctorFile, "file", "", "path to the JSONL log file (overrides $SWARMIA_LOG_FILE and the default)")
	rootCmd.AddCommand(doctorCmd)
}

// logPathFor is eventsPath without creating the state directory.
func logPathFor(flagVal string) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	if env := os.Getenv("SWARMIA_LOG_FILE"); env != "" {
		return env, nil
	}
	dir, err := repoStateDir(projectDir())
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "events.jsonl"), nil
}

// doctorReport is what doctor found. Times are omitted when unknown.
type doctorReport struct {
	Version    string `json:"version"`
	Platform   string `json:"platform"`
	Repository string `json:"repository,omitempty"`
	// LaunchDir is the project directory relative to the repository, when
	// it's below the root.
	LaunchDir string         `json:"launch_dir,omitempty"`
	StateDir  string         `json:"state_dir"`
	Config    doctorConfig   `json:"config"`
	EventLog  doctorLog      `json:"event_log"`
	Runs      doctorRuns     `json:"process_runs"`
	Delivery  doctorDelivery `json:"delivery"`
	Sessions  doctorSessions `json:"sessions"`
	Errors    []doctorError  `json:"recent_errors"`
	// CrashOutput is set when the error log holds runtime crash output,
	// which has no time.
	CrashOutput bool    `json:"crash_output"`
	Checks      []check `json:"checks"`
	// Status and Summary say whether swarmia-cli appears to work: Status is checkOK, checkWarn or
	// checkFail.
	Status  string `json:"status"`
	Summary string `json:"summary"`
}

type doctorConfig struct {
	Token          string `json:"token,omitempty"` // masked
	TokenSource    string `json:"token_source,omitempty"`
	Endpoint       string `json:"endpoint,omitempty"`
	EndpointSource string `json:"endpoint_source,omitempty"`
	Prompts        bool   `json:"prompts"`
	Error          string `json:"error,omitempty"`
}

type doctorLog struct {
	Bytes     int64      `json:"bytes"`
	Modified  *time.Time `json:"modified,omitempty"`
	LastEvent *lastEvent `json:"last_event,omitempty"`
	// Unreadable says why the log's last event can't be read, if it can't.
	Unreadable string `json:"unreadable,omitempty"`
}

// lastEvent is the newest event hooks recorded: from the log, or, when the
// log was folded since, the session store.
type lastEvent struct {
	At      time.Time `json:"at"`
	Agent   string    `json:"agent"`
	Session string    `json:"session"`
	Hook    string    `json:"hook,omitempty"`
	Source  string    `json:"source"` // "log" or "sessions"
}

type doctorRuns struct {
	LastStarted   *time.Time `json:"last_started,omitempty"`
	LastSucceeded *time.Time `json:"last_succeeded,omitempty"`
	LastFailed    *time.Time `json:"last_failed,omitempty"`
	// LastFailure is the error log's latest failed background run. It may be older than LastFailed:
	// a failure that repeats is logged once a day, and failed foreground runs aren't logged.
	LastFailure   string     `json:"last_failure,omitempty"`
	LastFailureAt *time.Time `json:"last_failure_at,omitempty"`
}

type doctorDelivery struct {
	Unreadable  string     `json:"unreadable,omitempty"` // why delivery.json can't be read
	Failures    int        `json:"failures"`
	NextAttempt *time.Time `json:"next_attempt,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
}

type doctorSessions struct {
	Stored   int `json:"stored"`
	Sent     int `json:"sent"`
	Rejected int `json:"rejected"`
	NotSent  int `json:"not_sent"`
	Partial  int `json:"partial"`
	SetAside int `json:"set_aside"` // unreadable files kept as .corrupt
	// Unreadable are session files doctor can't read or parse.
	Unreadable int        `json:"unreadable"`
	DirError   string     `json:"dir_error,omitempty"` // why sessions/ can't be listed
	LastSent   *time.Time `json:"last_sent,omitempty"`
	// Rejections are the distinct reasons sessions were rejected, a few at most.
	Rejections []string `json:"rejections,omitempty"`
}

type doctorError struct {
	At      time.Time `json:"at"`
	Command string    `json:"command"`
	Version string    `json:"version"`
	Code    string    `json:"code"`
	Session string    `json:"session,omitempty"`
	Message string    `json:"message"`
}

const (
	// doctorErrorWindow is how far back doctor shows the error log's entries,
	// and doctorMaxErrors how many at most.
	doctorErrorWindow = 7 * 24 * time.Hour
	doctorMaxErrors   = 10
	// doctorLogTail is how much of the event log's end is read to find its
	// last event.
	doctorLogTail = 1 << 20
)

// diagnose gathers what doctor reports for the project, whose repository's
// root is root ("" outside one) and whose event log is logPath.
func diagnose(root, logPath string, offline bool, now time.Time) doctorReport {
	stateDir := filepath.Dir(logPath)
	d := doctorReport{
		Version:    version,
		Platform:   runtime.GOOS + "/" + runtime.GOARCH,
		Repository: displayPath("", root),
		StateDir:   displayPath("", stateDir),
		Errors:     []doctorError{},
	}
	pd := projectDir()
	if root != "" && !samePath(root, pd) {
		d.LaunchDir = displayPath(root, pd)
	}
	cfg, cfgErr := config.Load(configDir(root))
	if cfgErr != nil {
		d.Config.Error = homeRelative(cfgErr.Error())
	} else {
		d.Config = doctorConfig{TokenSource: cfg.TokenSource, Endpoint: cfg.Endpoint,
			EndpointSource: cfg.EndpointSource, Prompts: cfg.Prompts}
		if cfg.Token != "" {
			d.Config.Token = cfg.MaskedToken()
		}
	}

	if fi, err := os.Stat(logPath); err == nil {
		mod := fi.ModTime()
		d.EventLog.Bytes, d.EventLog.Modified = fi.Size(), &mod
		var err error
		if d.EventLog.LastEvent, err = lastLoggedEvent(logPath, fi.Size()); err != nil {
			d.EventLog.Unreadable = cleanMessage(err.Error(), root)
		}
	}
	var newest *lastEvent
	d.Sessions, newest = storedSessions(filepath.Join(stateDir, "sessions"))
	if d.EventLog.LastEvent == nil && d.EventLog.Unreadable == "" {
		d.EventLog.LastEvent = newest
	}

	d.Runs.LastStarted = stampTime(stateDir, runStartedStamp)
	d.Runs.LastSucceeded = stampTime(stateDir, runFinishedStamp)
	d.Runs.LastFailed = stampTime(stateDir, runFailedStamp)
	entries, crashed := errlog.Entries(stateDir, time.Time{}, 1000)
	d.CrashOutput = crashed
	for _, e := range entries {
		if e.Code == "process_failed" || e.Code == "panic_process" {
			d.Runs.LastFailure = e.Code + ": " + cleanMessage(e.Message, root)
			at := e.At
			d.Runs.LastFailureAt = &at
		}
		if now.Sub(e.At) <= doctorErrorWindow {
			d.Errors = append(d.Errors, doctorError{At: e.At, Command: e.Command, Version: e.Version, Code: e.Code,
				Session: e.Session, Message: cleanMessage(e.Message, root)})
		}
	}
	if len(d.Errors) > doctorMaxErrors {
		d.Errors = d.Errors[len(d.Errors)-doctorMaxErrors:]
	}

	b, err := deliver.BackoffOf(stateDir)
	d.Delivery = doctorDelivery{Failures: b.Failures, LastError: cleanMessage(b.LastError, root)}
	if err != nil {
		d.Delivery.Unreadable = cleanMessage(err.Error(), root)
	}
	if !b.NextAttempt.IsZero() {
		d.Delivery.NextAttempt = &b.NextAttempt
	}

	d.Checks = environmentChecks(envInput{
		projectDir: pd, repoRoot: root, fromAgent: os.Getenv("CLAUDE_PROJECT_DIR") != "",
		stateDir: stateDir, cfg: cfg, cfgErr: cfgErr, offline: offline,
	})
	d.Status, d.Summary = d.summary()
	return d
}

// cleanMessage is an error message fit for doctor's output: one line, the
// repository at root shown as <repo> and the home directory as ~, at most 300
// bytes.
func cleanMessage(msg, root string) string {
	msg, _, _ = strings.Cut(msg, "\n")
	if root != "" {
		msg = strings.ReplaceAll(msg, root, "<repo>")
	}
	return truncate(homeRelative(msg), 300)
}

func stampTime(stateDir, name string) *time.Time {
	fi, err := os.Stat(filepath.Join(stateDir, name))
	if err != nil {
		return nil
	}
	t := fi.ModTime()
	return &t
}

// lastLoggedEvent is the last event in the log at path, of size bytes, from
// its last complete record in the final doctorLogTail bytes; nil if the log is
// empty.
func lastLoggedEvent(path string, size int64) (*lastEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	from := max(size-doctorLogTail, 0)
	data := make([]byte, size-from)
	if n, err := f.ReadAt(data, from); err != nil && n < len(data) {
		return nil, err
	}
	lines := bytes.Split(data, []byte("\n"))
	if from > 0 {
		lines = lines[1:] // the first is likely cut
	}
	for i := len(lines) - 1; i >= 0; i-- {
		rec, ok := events.Parse(lines[i])
		if !ok {
			continue
		}
		var ev struct {
			SessionID string `json:"session_id"`
			Hook      string `json:"hook_event_name"`
		}
		json.Unmarshal(rec.Event, &ev)
		at, err := time.Parse(time.RFC3339Nano, rec.LoggedAt)
		if err != nil {
			continue
		}
		ag := rec.Agent
		if ag == "" {
			ag = agent.ClaudeCode.Name
		}
		return &lastEvent{At: at, Agent: ag, Session: ev.SessionID, Hook: ev.Hook, Source: "log"}, nil
	}
	if size == 0 {
		return nil, nil
	}
	return nil, fmt.Errorf("no complete record in its last %s", humanBytes(int64(len(data))))
}

// storedSessions counts the sessions in dir by delivery state, and returns
// the one with the latest activity as a last event. It reads the files
// without changing them, unlike report.Store.
func storedSessions(dir string) (doctorSessions, *lastEvent) {
	var out doctorSessions
	var newest *lastEvent
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			out.DirError = homeRelative(err.Error())
		}
		return out, nil
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".corrupt") {
			out.SetAside++
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue // a run pruned or replaced it since ReadDir
		} else if err != nil {
			out.Unreadable++
			continue
		}
		var s struct {
			ID       string           `json:"id"`
			Agent    string           `json:"agent"`
			EndedAt  time.Time        `json:"ended_at"`
			Partial  bool             `json:"partial"`
			Delivery *report.Delivery `json:"delivery"`
		}
		if json.Unmarshal(data, &s) != nil {
			out.Unreadable++
			continue
		}
		out.Stored++
		switch d := s.Delivery; {
		case s.Partial:
			out.Partial++
		case d == nil:
			out.NotSent++
		case d.Rejected != "":
			out.Rejected++
			if r := cleanMessage(d.Rejected, ""); len(out.Rejections) < 3 && !slices.Contains(out.Rejections, r) {
				out.Rejections = append(out.Rejections, r)
			}
		default:
			out.Sent++
		}
		if d := s.Delivery; d != nil && d.Rejected == "" && (out.LastSent == nil || d.SentAt.After(*out.LastSent)) {
			t := d.SentAt
			out.LastSent = &t
		}
		if newest == nil || s.EndedAt.After(newest.At) {
			newest = &lastEvent{At: s.EndedAt, Agent: s.Agent, Session: s.ID, Source: "sessions"}
		}
	}
	return out, newest
}

// writeText prints the report for people, styled by st.
func (d doctorReport) writeText(out io.Writer, st styler) {
	now := time.Now()
	when := func(t *time.Time) string {
		if t == nil {
			return "never"
		}
		return t.Local().Format("2006-01-02 15:04") + st.dim(" ("+ago(now.Sub(*t))+")")
	}
	field := func(label, value string) {
		if label != "" {
			label += ":"
		}
		fmt.Fprintf(out, "  %s %s\n", st.dim(fmt.Sprintf("%-11s", label)), value)
	}
	heading := func(title string) { fmt.Fprintf(out, "\n%s\n", st.bold(title)) }

	fmt.Fprintf(out, "%s %s\n", st.bold("swarmia-cli "+d.Version), st.dim("("+d.Platform+")"))
	repo := d.Repository
	if repo == "" {
		repo = "(not in a git repository)"
	}
	if d.LaunchDir != "" {
		repo += st.dim("  (run in " + d.LaunchDir + ")")
	}
	field("repository", repo)
	field("state dir", d.StateDir)

	heading("Configuration")
	if d.Config.Error != "" {
		field("", st.red("can't be read: "+d.Config.Error))
	} else {
		token := st.red("not set, so sessions aren't sent")
		if d.Config.Token != "" {
			token = d.Config.Token + st.dim("  ("+d.Config.TokenSource+")")
		}
		prompts := "shared"
		if !d.Config.Prompts {
			prompts = "withheld"
		}
		field("token", token)
		field("endpoint", d.Config.Endpoint+st.dim("  ("+d.Config.EndpointSource+")"))
		field("prompts", prompts)
	}

	heading("Activity")
	logLine := humanBytes(d.EventLog.Bytes)
	if d.EventLog.Modified == nil {
		logLine = "none yet"
	}
	field("event log", logLine)
	if e := d.EventLog.LastEvent; e != nil {
		hook := ""
		if e.Hook != "" {
			hook = ", " + e.Hook
		}
		field("last event", when(&e.At)+"  "+e.Agent+", session "+shortID(e.Session)+hook)
	} else if d.EventLog.Unreadable != "" {
		field("last event", st.red("can't be read from the event log: "+d.EventLog.Unreadable))
	} else {
		field("last event", st.yellow("none recorded"))
	}
	r := d.Runs
	succeeded := when(r.LastSucceeded)
	if r.LastStarted != nil && r.LastSucceeded == nil {
		succeeded = st.yellow(succeeded)
	}
	field("process", "last started "+when(r.LastStarted))
	field("", "last succeeded "+succeeded)
	if r.LastFailed != nil {
		field("", st.status(d.runStatus(), "last failed ")+when(r.LastFailed))
	}
	if r.LastStarted != nil && (r.LastSucceeded == nil || r.LastStarted.After(*r.LastSucceeded)) &&
		(r.LastFailed == nil || r.LastStarted.After(*r.LastFailed)) {
		field("", st.dim("the last run's outcome isn't recorded: it's still running, or it was stopped"))
	}
	switch dl := d.Delivery; {
	case dl.Unreadable != "":
		field("delivery", st.red("its state can't be read: "+dl.Unreadable))
	case dl.NextAttempt != nil && dl.NextAttempt.After(now):
		field("delivery", st.yellow(fmt.Sprintf("backing off until %s after %d failure(s): %s",
			dl.NextAttempt.Local().Format("2006-01-02 15:04"), dl.Failures, dl.LastError)))
	case dl.Failures > 0:
		field("delivery", st.yellow(fmt.Sprintf("%d failure(s) in a row, retried on the next run; last error: %s", dl.Failures, dl.LastError)))
	case d.Config.Error != "":
		field("delivery", "off (the configuration can't be read)")
	case d.Config.Token == "":
		field("delivery", "off (no token)")
	default:
		field("delivery", "no failures recorded")
	}
	s := d.Sessions
	if s.DirError != "" {
		field("sessions", st.red("can't be listed: "+s.DirError))
	}
	rejected := fmt.Sprintf("%d rejected", s.Rejected)
	if s.Rejected > 0 {
		rejected = st.yellow(rejected)
	}
	counts := fmt.Sprintf("%d stored: %d sent, %s, %d never sent", s.Stored, s.Sent, rejected, s.NotSent)
	if s.Partial > 0 {
		counts += fmt.Sprintf(", %d partial", s.Partial)
	}
	field("sessions", counts)
	if s.NotSent > 0 && d.Config.Token != "" {
		field("", st.dim("(`swarmia-cli report` says why a session isn't sent)"))
	}
	if s.LastSent != nil {
		field("", "last sent "+when(s.LastSent))
	}
	for _, r := range s.Rejections {
		field("", st.yellow("rejected: ")+r)
	}
	if s.Unreadable > 0 {
		field("", st.yellow(fmt.Sprintf("%d session file(s) can't be read", s.Unreadable)))
	}
	if s.SetAside > 0 {
		field("", fmt.Sprintf("%d unreadable session file(s) set aside", s.SetAside))
	}

	heading(fmt.Sprintf("Errors logged in the last %d days", int(doctorErrorWindow.Hours()/24)))
	if len(d.Errors) == 0 && !d.CrashOutput {
		fmt.Fprintln(out, "  "+st.dim("none"))
	}
	if d.CrashOutput {
		fmt.Fprintln(out, "  "+st.yellow("errors.log also has crash output; see it in the state dir"))
	}
	for _, e := range d.Errors {
		sess := ""
		if e.Session != "" {
			sess = " session=" + shortID(e.Session)
		}
		fmt.Fprintf(out, "  %s  %s  %s: %s\n", st.dim(e.At.Local().Format("2006-01-02 15:04")),
			st.dim(e.Command+" "+e.Version), st.red(e.Code)+sess, e.Message)
	}

	heading("Checks")
	writeChecks(out, st, d.Checks, false)

	fmt.Fprintf(out, "\n%s %s\n", strings.TrimSpace(st.mark(d.Status)), st.bold(st.status(d.Status, d.Summary)))
}

// runStatus is checkWarn when the last process run that finished failed.
func (d doctorReport) runStatus() string {
	r := d.Runs
	if r.LastFailed != nil && (r.LastSucceeded == nil || r.LastFailed.After(*r.LastSucceeded)) {
		return checkWarn
	}
	return checkOK
}

// summary says in one line whether swarmia-cli appears to work in the repository, and its status.
func (d doctorReport) summary() (string, string) {
	var fails, warns int
	noToken := false
	for _, c := range d.Checks {
		switch {
		case c.Name == "token" && c.Status == checkFail:
			noToken = true
		case c.Status == checkFail:
			fails++
		case c.Status == checkWarn:
			warns++
		}
	}
	var notes []string
	if noToken {
		notes = append(notes, "no token is configured")
	}
	if fails > 0 {
		notes = append(notes, plural(fails, "check")+" failed")
	}
	if warns > 0 {
		verb := " warn"
		if warns == 1 {
			verb = " warns"
		}
		notes = append(notes, plural(warns, "check")+verb)
	}
	if d.runStatus() == checkWarn {
		notes = append(notes, "the last process run failed")
	}
	if dl := d.Delivery; dl.Unreadable != "" || dl.Failures > 0 {
		notes = append(notes, "sending sessions fails")
	}
	if d.Sessions.DirError != "" || d.Sessions.Unreadable > 0 {
		notes = append(notes, "some stored sessions can't be read")
	}
	switch {
	case noToken || fails > 0:
		return checkFail, "swarmia-cli doesn't work in this repository: " + strings.Join(notes, ", ") + "."
	case len(notes) > 0:
		return checkWarn, "swarmia-cli works here, but " + strings.Join(notes, ", ") + "."
	case d.EventLog.LastEvent == nil && d.EventLog.Unreadable == "":
		return checkOK, "swarmia-cli is installed here, but hasn't recorded anything yet: start an agent session to try it."
	default:
		return checkOK, "swarmia-cli is set up and working in this repository."
	}
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// writeChecks prints checks, one per line with its hint below; with
// problemsOnly, those that failed or warn.
func writeChecks(out io.Writer, st styler, checks []check, problemsOnly bool) {
	indent := "        "
	if st.on {
		indent = "     "
	}
	for _, c := range checks {
		if problemsOnly && c.Status != checkWarn && c.Status != checkFail {
			continue
		}
		msg := c.Message
		if c.Status == checkSkip {
			msg = st.dim(msg)
		}
		fmt.Fprintf(out, "  %s  %s\n", st.mark(c.Status), msg)
		if c.Hint != "" {
			fmt.Fprintf(out, "%s%s\n", indent, st.dim(c.Hint))
		}
	}
}

func ago(d time.Duration) string {
	switch {
	case d < 0:
		return "in the future"
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KiB", n>>10)
	default:
		return fmt.Sprintf("%d bytes", n)
	}
}

// swarmiaCommand is the command that runs swarmia-cli in the repository at
// root: the repository's launcher or npm dependency when this binary is the
// one they run, else this binary's absolute path.
func swarmiaCommand(root string) string {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return binaryName
	}
	if root == "" {
		root = projectDir()
	}
	return refForExecutable(exe, root, agent.ScopeUser).cmd
}

// agentPrompt is a prompt for a coding agent to check its swarmia-cli setup,
// running it as command.
func agentPrompt(command, ver string) string {
	return strings.NewReplacer("{cmd}", command, "{version}", ver).Replace(`Check my swarmia-cli setup in this repository, then give me a short pass/fail summary. Don't change any files, and don't run ` + "`swarmia-cli send`" + `: sessions are sent automatically when they end, so unsent sessions from this one are expected. If you see a token anywhere, show only its first and last four characters.

swarmia-cli {version} is run here as:

    {cmd}

1. Run ` + "`{cmd} doctor`" + ` and explain its results: what works, what doesn't, and what I should do about each WARN or FAIL.
2. Compare the directory you were started in with the repository that doctor reports. Claude Code reads project settings only from .claude/ in the directory it starts in. If you were started below the repository root, say whether swarmia-cli's hooks are installed in that directory or at user scope.
3. Check whether your own hooks fired in this session. You ran doctor through your shell tool, so if your hooks work, the "last event" doctor shows is from the last minute or two. If you know your session id, check that the event's session matches it. If the last event is older, your hooks didn't run. If doctor says it can't read the last event, say so instead of guessing.
4. If your shell commands run in a sandbox, say so. A sandbox can stop doctor from writing to the state directory even when the hooks, which may run outside it, can. Mention it if doctor's state directory check failed.
`)
}
