package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/swarmia/swarmia-cli/internal/attribution"
	"github.com/swarmia/swarmia-cli/internal/config"
	"github.com/swarmia/swarmia-cli/internal/deliver"
	"github.com/swarmia/swarmia-cli/internal/errlog"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
	"github.com/swarmia/swarmia-cli/internal/payload"
	"github.com/swarmia/swarmia-cli/internal/report"
	"github.com/swarmia/swarmia-cli/internal/snapshot"
	"github.com/swarmia/swarmia-cli/internal/usage"
)

var (
	reportJSON    bool
	reportLimit   int
	reportSession string
	reportAllAuth bool
	reportFile    string
)

var reportCmd = &cobra.Command{
	Use:   "report",
	Short: "Show which committed lines came from recent agent sessions",
	Long: "report reads the local event log, matches each session's edits to the commits\n" +
		"they landed in, and prints the result. Only lines a commit itself introduced\n" +
		"are attributed to it, each classed as exact, normalized (only reformatted) or\n" +
		"modified (edited by a human).\n\n" +
		"Commits are considered if they are on any branch, were made after the session's\n" +
		"edits, and are yours: authored with your git email, or created on this\n" +
		"machine according to the reflog (--all-authors to include everyone). 'pushed' marks commits a remote-tracking branch contains; only those\n" +
		"would ever be sent.\n\n" +
		"--json prints exactly what delivery would send for each session: pushed\n" +
		"commits only, secrets redacted, commands stripped of heredoc bodies and inline\n" +
		"scripts, the agent's replies stripped of code blocks, prompts and replies\n" +
		"withheld if configuration opts out (see `swarmia-cli config`).\n" +
		"Nothing is sent by this command.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runReport(cmd.OutOrStdout())
	},
}

func init() {
	reportCmd.Flags().BoolVar(&reportJSON, "json", false, "print exactly what delivery would send, as JSON")
	reportCmd.Flags().IntVar(&reportLimit, "limit", 5, "show the N most recent sessions (0 = all)")
	reportCmd.Flags().StringVar(&reportSession, "session", "", "show only the session with this id (or id prefix)")
	reportCmd.Flags().BoolVar(&reportAllAuth, "all-authors", false, "consider commits by any author, not just your git email")
	reportCmd.Flags().StringVar(&reportFile, "file", "", "path to the JSONL log file (overrides $SWARMIA_LOG_FILE and the default)")
	rootCmd.AddCommand(reportCmd)
}

func runReport(out io.Writer) error {
	opts, repo, err := processOptions(reportFile, !reportAllAuth, true)
	if err != nil {
		return err
	}
	cfg, err := config.Load(configDir(repo.Root))
	if err != nil {
		return err
	}
	errlog.Setup(errlog.Dir(opts.LogPath), "report", version)
	var payloads []payload.Payload
	if reportJSON {
		// Built before the sessions are saved, so a payload that panics is recorded.
		opts.AfterAttribute = func(sessions []*report.Session) error {
			payloads = buildPayloads(selectSessions(sessions), cfg)
			return nil
		}
	}
	res, err := report.Process(opts)
	if err != nil {
		return err
	}
	sessions := selectSessions(res.Sessions)

	if reportJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(payloads)
	}
	if n := recentErrors(opts.StateDir, opts.Now); n != "" {
		fmt.Fprintf(out, "%s\n\n", n)
	}
	if len(sessions) == 0 {
		fmt.Fprintf(out, "No agent sessions logged yet (%s).\n", opts.StateDir)
		return nil
	}
	showDelivery = cfg.Token != ""
	if !showDelivery {
		fmt.Fprintf(out, "No token is configured, so nothing is sent (see `swarmia-cli config`).\n\n")
	}
	if w := upgradeWarning(opts.StateDir); showDelivery && w != "" {
		fmt.Fprintf(out, "Warning: %s\n\n", w)
	}
	if showDelivery {
		notSent = deliver.Explain(sessions, deliveryOptions(cfg, opts, false))
	}
	for i, s := range sessions {
		if i > 0 {
			fmt.Fprintln(out)
		}
		writeSessionText(out, s)
	}
	return nil
}

const recentErrorsWindow = 7 * 24 * time.Hour

// recentErrors says how many errors the error log in stateDir holds from the
// last recentErrorsWindow, and where it is; "" if none.
func recentErrors(stateDir string, now time.Time) string {
	sum := errlog.Recent(stateDir, now.Add(-recentErrorsWindow))
	if sum.Count == 0 {
		return ""
	}
	return fmt.Sprintf("%d error(s) logged in the last %d days, the latest %s at %s. See %s",
		sum.Count, int(recentErrorsWindow.Hours()/24), sum.Code, sum.Latest.Local().Format("2006-01-02 15:04"), errlog.Path(stateDir))
}

func selectSessions(sessions []*report.Session) []*report.Session {
	if reportSession != "" {
		var out []*report.Session
		for _, s := range sessions {
			if strings.HasPrefix(s.ID, reportSession) {
				out = append(out, s)
			}
		}
		return out
	}
	if reportLimit > 0 && len(sessions) > reportLimit {
		return sessions[:reportLimit]
	}
	return sessions
}

// showDelivery adds each session's delivery state to the text report; only
// meaningful when a token is configured. notSent maps a session id to why it
// isn't sent (see deliver.Explain).
var (
	showDelivery bool
	notSent      map[string]string
)

func writeSessionText(out io.Writer, s *report.Session) {
	defer func() {
		switch {
		case showDelivery:
			fmt.Fprintf(out, "  %s\n", deliveryState(s))
		case s.Partial:
			fmt.Fprintln(out, "  partial: an earlier session file was unreadable and set aside")
		}
	}()
	local := func(t time.Time) string { return t.Local().Format("2006-01-02 15:04") }
	model := s.Model
	if model == "" {
		model = s.Agent
	}
	if s.AgentWrapper != "" {
		model += " in " + s.AgentWrapper
	}
	// The span shown is the session's activity; its start or end coming much
	// later (a resume, a terminal closed days after) is noted apart.
	until := func(t time.Time) string {
		if y, m, d := t.Local().Date(); y == s.StartedAt.Local().Year() && m == s.StartedAt.Local().Month() && d == s.StartedAt.Local().Day() {
			return t.Local().Format("15:04")
		}
		return local(t)
	}
	end, ended := s.EndedAt, ""
	if last, ok := s.LastActivity(); ok && s.EndedAt.Sub(last) >= time.Hour {
		end, ended = last, fmt.Sprintf("  (last event %s)", until(s.EndedAt))
	}
	fmt.Fprintf(out, "Session %s  %s  %s → %s%s\n", shortID(s.ID), model, local(s.StartedAt), until(end), ended)
	shell := ""
	if n := s.ShellEdits(); n > 0 {
		shell = fmt.Sprintf(" (%d via shell)", n)
	}
	fmt.Fprintf(out, "  %d prompt(s), %d response(s), %d edit(s)%s, %d AI line(s) at session end\n", s.PromptCount(), s.ResponseCount(), len(s.Edits), shell, s.AILines())
	if s.ShellUnrecorded > 0 {
		fmt.Fprintf(out, "  %d shell command(s) may have edits that weren't recorded: the worktree snapshot took over %v, failed, or found a git operation stopped part way\n", s.ShellUnrecorded, snapshot.Budget)
		if s.ShellSkipped > 0 {
			fmt.Fprintf(out, "    %d of them skipped the snapshot, because earlier ones in that worktree took over %v\n", s.ShellSkipped, snapshot.Budget)
		}
	}
	if s.Usage != nil {
		if line := usageSummary(s.Usage.Totals()); line != "" {
			fmt.Fprintf(out, "  %s\n", line)
		}
	}
	if len(s.Commits()) == 0 {
		if s.AILines() > 0 {
			fmt.Fprintln(out, "  not committed yet")
		}
		return
	}
	for _, c := range s.Commits() {
		state := "local "
		if c.Pushed {
			state = "pushed"
		}
		fmt.Fprintf(out, "  %s  %s  %s\n", c.SHA[:7], state, truncate(c.Subject, 60))
		for _, f := range c.Files {
			fmt.Fprintf(out, "      %-44s %4d line(s)%s\n", f.Path, f.Total(), classBreakdown(f))
		}
	}
	if ai := s.AILines(); ai > 0 {
		survived := s.Survived(func(report.Commit) bool { return true })
		fmt.Fprintf(out, "  %d of %d AI line(s) committed unchanged or reformatted (%d%%)\n",
			survived, ai, 100*survived/ai)
	}
}

// usageSummary condenses token usage into one line, e.g.
// "271 model calls: 96.6M input tokens (99% cache reads), 402k output".
func usageSummary(totals []usage.Totals) string {
	var calls, input, cached, output int64
	for _, t := range totals {
		calls += t.Requests
		cached += t.CacheReadInputTokens
		input += t.InputTokens + t.CacheReadInputTokens + t.CacheCreation5mInputTokens + t.CacheCreation1hInputTokens
		output += t.OutputTokens
	}
	if calls == 0 {
		return ""
	}
	return fmt.Sprintf("%d model call(s): %s input tokens (%d%% cache reads), %s output",
		calls, humanCount(input), 100*cached/max(input, 1), humanCount(output))
}

func humanCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%dk", n/1_000)
	default:
		return fmt.Sprint(n)
	}
}

func deliveryState(s *report.Session) string {
	switch d := s.Delivery; {
	case s.Partial:
		return "not sent: an earlier session file was unreadable and set aside"
	case d == nil && notSent[s.ID] != "":
		return "not sent: " + notSent[s.ID]
	case d == nil:
		return "not sent yet"
	case d.Rejected == "payload too large":
		return "rejected by Swarmia: the session is over the size limit"
	case d.Rejected != "":
		return "rejected by Swarmia: " + d.Rejected
	default:
		return "sent " + d.SentAt.Local().Format("2006-01-02 15:04")
	}
}

func classBreakdown(f report.File) string {
	var parts []string
	for _, c := range []attribution.Class{attribution.Exact, attribution.Normalized, attribution.Modified} {
		if n := f.Count(c); n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, c))
		}
	}
	if len(parts) == 1 && f.Count(attribution.Exact) > 0 {
		return ""
	}
	return "  (" + strings.Join(parts, ", ") + ")"
}

// buildPayloads builds the payloads delivery would send for the sessions —
// the same builder, with redaction, prompt opt-out and the pushed-only rule —
// leaving out partial sessions and those in no repository Swarmia could know,
// as delivery does.
func buildPayloads(sessions []*report.Session, cfg config.Config) []payload.Payload {
	ctx := payloadContext(cfg)
	payloads := []payload.Payload{}
	for _, s := range sessions {
		if s.Partial {
			continue
		}
		var p payload.Payload
		var ok bool
		if s.Try(report.FailedPayload, func() { p, ok = payload.Build(s, ctx) }) && ok {
			payloads = append(payloads, p)
		}
	}
	return payloads
}

// payloadContext gathers what payloads need beyond the session itself, sent
// with the project's configuration cfg: for each worktree, its repository,
// whether its configuration lets prompts be shared, and the developer's email
// there.
func payloadContext(cfg config.Config) payload.Context {
	ctx := payload.Context{CLIVersion: version, Prompts: cfg.Prompts, ProjectDir: projectDir()}
	if dir, err := gitrepo.Canonical(ctx.ProjectDir); err == nil {
		ctx.ProjectDir = dir // as worktree roots are
	}
	if home, err := os.UserHomeDir(); err == nil {
		ctx.Home, ctx.UserName = home, filepath.Base(home)
	}
	if u, err := user.Current(); err == nil {
		ctx.UserName = u.Username
	}
	known := map[string]payload.RepoInfo{} // it spawns git: once per worktree
	ctx.Repo = func(root string) payload.RepoInfo {
		if ri, ok := known[root]; ok {
			return ri
		}
		ri := payload.RepoInfo{
			Slug:        payload.RepoSlug(gitOutput(root, "remote", "get-url", "origin"), sshHostName),
			AuthorEmail: authorEmail(root),
		}
		if cfg, err := config.Load(root); err == nil {
			ri.Prompts = cfg.Prompts // a broken config withholds them
		}
		known[root] = ri
		return ri
	}
	return ctx
}

// authorEmail is the email the developer's next commit in dir would carry:
// $GIT_AUTHOR_EMAIL, else user.email (git var resolves it as git commit does).
// It's "" when neither is set rather than the address git would guess from
// the user and host names, which would only leak the hostname. The name is
// set to a placeholder: it's unused, and git refuses a missing one too.
func authorEmail(dir string) string {
	ident := gitOutput(dir, "-c", "user.useConfigOnly=true", "-c", "user.name=-", "var", "GIT_AUTHOR_IDENT")
	start, end := strings.LastIndexByte(ident, '<'), strings.LastIndexByte(ident, '>')
	if start < 0 || end < start {
		return ""
	}
	return ident[start+1 : end]
}

func gitOutput(dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// sshHostName resolves an SSH host alias from ~/.ssh/config to the host it
// connects to, as ssh would: `ssh -G` prints the resolved configuration without
// connecting. It gives "" if ssh isn't available or doesn't answer in time.
func sshHostName(alias string) string {
	if alias == "" || strings.HasPrefix(alias, "-") {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ssh", "-G", "--", alias).Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if name, ok := strings.CutPrefix(line, "hostname "); ok {
			return strings.TrimSpace(name)
		}
	}
	return ""
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
