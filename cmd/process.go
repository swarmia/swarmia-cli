package cmd

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/spf13/cobra"

	"github.com/swarmia/swarmia-cli/internal/config"
	"github.com/swarmia/swarmia-cli/internal/deliver"
	"github.com/swarmia/swarmia-cli/internal/errlog"
	"github.com/swarmia/swarmia-cli/internal/fslock"
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
	"github.com/swarmia/swarmia-cli/internal/report"
	"github.com/swarmia/swarmia-cli/internal/snapshot"
)

var (
	processFile       string
	processBackground bool
	processWait       bool
	processDelayed    bool
)

var processCmd = &cobra.Command{
	Use:   "process",
	Short: "Fold the event log into per-session records and attribute them to commits",
	Long: "process brings the local session store up to date: it folds the raw event log\n" +
		"into one compact record per session (dropping the bulky whole-file payloads)\n" +
		"and empties the log, matches each session's edits to commits, and deletes\n" +
		"sessions inactive for 30 days. Attribution is only recomputed when a session's\n" +
		"edits or candidate commits changed; rebased or amended commits drop out and\n" +
		"their replacements are matched. It also deletes the copies of changed files that\n" +
		"log-hook made around shell commands and edits and nothing needs any more.\n\n" +
		"If a token is configured (see `swarmia-cli config`), changed sessions are then\n" +
		"delivered to Swarmia (see `swarmia-cli send`); without one nothing is sent.\n\n" +
		"log-hook starts it in the background when a session ends or the log grows\n" +
		"large, and report runs it (without delivering) before printing, so running it\n" +
		"by hand is rarely needed.",
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) (err error) {
		if !processDelayed {
			_, err := runProcess(cmd)
			return err
		}
		path, err := eventsPath(processFile)
		if err != nil {
			return quietIf(processBackground, err)
		}
		errlog.Setup(errlog.Dir(path), "process", version)
		for range delayedAttempts {
			if !awaitResendDue(filepath.Dir(path)) {
				return nil
			}
			if undelivered, err := runProcess(cmd); !undelivered {
				return err
			}
		}
		return nil
	},
}

// delayedAttempts is how many times a delayed run tries to deliver, each time after
// awaitResendDue: the computer may have woken without a network.
const delayedAttempts = 5

// runProcess does one run. undelivered says that sending the sessions failed, or was put
// off because it had before.
func runProcess(cmd *cobra.Command) (undelivered bool, err error) {
	opts, repo, err := processOptions(processFile, true, !processBackground || processWait)
	if err != nil {
		return false, quietIf(processBackground, err)
	}
	errDir := errlog.Dir(opts.LogPath)
	errlog.Setup(errDir, "process", version)
	if processBackground {
		// A background run's stderr goes nowhere, so its failures go to the error log.
		if errDir != "" {
			if f, err := errlog.CrashOutput(errDir); err == nil {
				debug.SetCrashOutput(f, debug.CrashOptions{})
				f.Close()
			}
		}
		defer func() {
			if r := recover(); r != nil {
				errlog.Panic("panic_process", "", r, debug.Stack())
				err = nil
			}
		}()
	}
	// Last, as it may wait for running hooks, and even if the rest fails: on a
	// full disk, this is what frees space for the next run. Also if another run
	// holds the lock: report and send do, and don't prune.
	defer func() {
		store := snapshot.Store{Dir: filepath.Join(opts.StateDir, snapshotsDir)}
		if err := store.Prune(opts.Now); err != nil {
			errlog.Error("snapshot_prune_failed", "", err)
		}
	}()
	opts.Locked = func() { markRunStarted(opts.StateDir, opts.Now) }
	var delivered deliver.Outcome
	if cfg, err := config.Load(configDir(repo.Root)); err == nil && cfg.Token != "" {
		opts.AfterAttribute = func(sessions []*report.Session) error {
			delivered, err = deliver.Deliver(sessions, deliveryOptions(cfg, opts, false))
			undelivered = delivered.BackingOff || err != nil && !errors.Is(err, deliver.ErrUpgradeRequired)
			logDeliveryError(err)
			return quietIf(processBackground, err) // not logged again as process_failed
		}
	} else if err != nil && processBackground {
		errlog.Error("config_unreadable", "", err)
	}
	res, err := report.Process(opts)
	if errors.Is(err, report.ErrBusy) {
		return false, nil // a run is already in progress
	}
	if err != nil {
		if processBackground {
			errlog.Error("process_failed", "", err)
		}
		return undelivered, quietIf(processBackground, err)
	}
	if !processBackground {
		fmt.Fprintf(cmd.OutOrStdout(), "folded %d event(s); %d session(s) stored; %d pruned\n",
			res.Folded, len(res.Sessions), res.Pruned)
		if delivered.Sent > 0 {
			fmt.Fprintf(cmd.OutOrStdout(), "sent %d session(s) to Swarmia\n", delivered.Sent)
		}
	}
	return undelivered, nil
}

func init() {
	processCmd.Flags().StringVar(&processFile, "file", "", "path to the JSONL log file (overrides $SWARMIA_LOG_FILE and the default)")
	processCmd.Flags().BoolVar(&processBackground, "background", false, "skip if another run is in progress and print nothing (used by log-hook)")
	processCmd.Flags().BoolVar(&processWait, "wait", false, "wait for a run in progress rather than skipping, even with --background (used by log-hook at session end)")
	processCmd.Flags().BoolVar(&processDelayed, "delayed", false, "first wait until 15 minutes after the last run, or do nothing if another run already waits for that; wait and run again, a few times, if Swarmia can't be reached (used by log-hook)")
	rootCmd.AddCommand(processCmd)
}

// quietIf drops err for background runs, which have nowhere to report it.
func quietIf(background bool, err error) error {
	if background {
		return nil
	}
	return err
}

// processOptions resolves the log and state directory for the current
// project, and its repository: the clone's main worktree if the project's was
// removed, and the zero Repo if the project isn't in one (it may hold
// several), whose sessions are still processed. byAuthor limits each
// repository's candidate commits to the user's git email there.
func processOptions(logFlag string, byAuthor, wait bool) (report.ProcessOptions, gitrepo.Repo, error) {
	repo, repoErr := gitrepo.Find(projectDir())
	logPath, err := eventsPath(logFlag)
	if err != nil {
		return report.ProcessOptions{}, repo, err
	}
	if repoErr != nil {
		repo, _ = mainWorktree(filepath.Dir(logPath)) // the worktree was removed since
	}
	opts := report.ProcessOptions{
		Options:  report.Options{FallbackRoot: repo.Root},
		LogPath:  logPath,
		StateDir: filepath.Dir(logPath),
		Wait:     wait,
		Now:      time.Now(),
	}
	opts.Worktree = describeWorktree
	opts.Removed, opts.Origin = describeRemoved(opts.StateDir), cloneOrigin
	if byAuthor {
		opts.AuthorEmail = func(root string) string { return authorEmail(root) }
	}
	return opts, repo, nil
}

// snapshotsDir is where log-hook keeps its snapshots around shell commands and
// edits, in the state directory.
const snapshotsDir = "snapshots"

// backgroundLogSize is the log size at which log-hook folds it without waiting
// for the session to end.
const backgroundLogSize = 8 << 20

// runStartedStamp is touched in the state directory whenever a process run
// takes the lock; log-hook paces the runs it starts by it.
const runStartedStamp = "run-started"

func markRunStarted(stateDir string, now time.Time) {
	path := filepath.Join(stateDir, runStartedStamp)
	// No O_TRUNC: only the time matters, and the file may not be ours.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	f.Close()
	os.Chtimes(path, now, now)
}

// sinceRunStarted is how long ago a process run last took the lock; a long
// time if none has.
func sinceRunStarted(stateDir string, now time.Time) time.Duration {
	fi, err := os.Stat(filepath.Join(stateDir, runStartedStamp))
	if err != nil {
		return math.MaxInt64
	}
	return now.Sub(fi.ModTime())
}

// delayedRunLock is held in the state directory by the one run that waits in
// awaitResendDue.
const delayedRunLock = "delayed-run.lock"

// resendPoll is how often a waiting run checks the time: a single long sleep would be
// extended by the time the computer sleeps.
var resendPoll = time.Minute

// awaitResendDue waits until resendDue. ok is false if another run already waits: it
// reads the log only after it stops waiting, so it has every event logged by now.
func awaitResendDue(stateDir string) (ok bool) {
	f, err := os.OpenFile(filepath.Join(stateDir, delayedRunLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		errlog.Error("delayed_run_failed", "", err)
		return false
	}
	defer f.Close()
	unlock, ok, err := fslock.TryLock(f)
	if err != nil {
		errlog.Error("delayed_run_failed", "", err)
	}
	if err != nil || !ok {
		return false
	}
	defer unlock()
	for !resendDue(stateDir, time.Now()) {
		left := deliver.MinResendInterval - sinceRunStarted(stateDir, time.Now())
		time.Sleep(min(max(left, 0)+time.Millisecond, resendPoll))
	}
	return true
}

// startDelayedProcess is startBackgroundProcess for a run that first waits until it
// can resend sessions (see awaitResendDue).
var startDelayedProcess = func(logPath string) {
	launchProcess(logPath, delayedFlags...)
}

var delayedFlags = []string{"--wait", "--delayed"}

// startBackgroundProcess launches `swarmia-cli process --background`, detached
// so it outlives the hook and never delays the agent. With wait, it waits for a
// run in progress instead of skipping: that run may have read the log before
// the events that started this one. It's a variable so tests can observe it.
var startBackgroundProcess = func(logPath string, wait bool) {
	if wait {
		launchProcess(logPath, "--wait")
	} else {
		launchProcess(logPath)
	}
}

func processFlags(logPath string, flags ...string) []string {
	return append([]string{"--background", "--file", logPath}, flags...)
}

func launchProcess(logPath string, flags ...string) {
	exe, err := os.Executable()
	if err != nil {
		logHookFailure(func() { errlog.Error("process_start_failed", "", err) })
		return
	}
	cmd := exec.Command(exe, append([]string{processCmd.Name()}, processFlags(logPath, flags...)...)...)
	cmd.Dir = projectDir()
	detach(cmd)
	if err := cmd.Start(); err != nil {
		logHookFailure(func() { errlog.Error("process_start_failed", "", err) })
		return
	}
	cmd.Process.Release()
}

// upgradeWarning is what Swarmia last said about upgrading this swarmia-cli
// version, from the delivery state in stateDir, for the developer; "" if it
// said nothing.
func upgradeWarning(stateDir string) string {
	u, ok := deliver.UpgradeFor(stateDir, version)
	switch {
	case !ok:
		return ""
	case u.Required:
		return fmt.Sprintf("Swarmia no longer accepts sessions from swarmia-cli %s, so none are sent until you upgrade it: %s", version, u.Message)
	default:
		return fmt.Sprintf("Swarmia asks you to upgrade swarmia-cli %s: %s", version, u.Message)
	}
}

func logDeliveryError(err error) {
	switch {
	case err == nil:
	case errors.Is(err, deliver.ErrUpgradeRequired):
		errlog.Error("deliver_upgrade_required", "", err)
	default:
		errlog.Error("deliver_failed", "", err)
	}
}

// deliveryOptions configures delivery for the project: every session goes
// where its configuration says.
func deliveryOptions(cfg config.Config, opts report.ProcessOptions, force bool) deliver.Options {
	return deliver.Options{
		Endpoint:   cfg.Endpoint,
		Token:      cfg.Token,
		CLIVersion: version,
		Context:    payloadContext(cfg),
		StateDir:   opts.StateDir,
		Now:        opts.Now,
		Force:      force,
	}
}
