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
	"github.com/swarmia/swarmia-cli/internal/gitrepo"
	"github.com/swarmia/swarmia-cli/internal/report"
	"github.com/swarmia/swarmia-cli/internal/snapshot"
)

var (
	processFile       string
	processBackground bool
	processWait       bool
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
		"log-hook made around shell commands and nothing needs any more.\n\n" +
		"If a token is configured (see `swarmia-cli config`), changed sessions are then\n" +
		"delivered to Swarmia (see `swarmia-cli send`); without one nothing is sent.\n\n" +
		"log-hook starts it in the background when a session ends or the log grows\n" +
		"large, and report runs it (without delivering) before printing, so running it\n" +
		"by hand is rarely needed.",
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) (err error) {
		opts, repo, err := processOptions(processFile, true, !processBackground || processWait)
		if err != nil {
			return quietIf(processBackground, err)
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
		// Stamped when the lock is taken: a start time from before the wait can be older than the
		// previous run's outcome, which doctor would then show as this run's.
		opts.Locked = func() { markRunStarted(opts.StateDir, time.Now()) }
		opts.Done = func(err error) {
			if err != nil {
				touchStamp(opts.StateDir, runFailedStamp, time.Now())
			} else {
				touchStamp(opts.StateDir, runFinishedStamp, time.Now())
			}
		}
		var delivered deliver.Outcome
		if cfg, err := config.Load(configDir(repo.Root)); err == nil && cfg.Token != "" {
			opts.AfterAttribute = func(sessions []*report.Session) error {
				delivered, err = deliver.Deliver(sessions, deliveryOptions(cfg, opts, false))
				logDeliveryError(err)
				return quietIf(processBackground, err) // not logged again as process_failed
			}
		} else if err != nil && processBackground {
			errlog.Error("config_unreadable", "", err)
		}
		res, err := report.Process(opts)
		if errors.Is(err, report.ErrBusy) {
			return nil // a run is already in progress
		}
		if err != nil {
			if processBackground {
				errlog.Error("process_failed", "", err)
			}
			return quietIf(processBackground, err)
		}
		if !processBackground {
			fmt.Fprintf(cmd.OutOrStdout(), "folded %d event(s); %d session(s) stored; %d pruned\n",
				res.Folded, len(res.Sessions), res.Pruned)
			if delivered.Sent > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "sent %d session(s) to Swarmia\n", delivered.Sent)
			}
		}
		return nil
	},
}

func init() {
	processCmd.Flags().StringVar(&processFile, "file", "", "path to the JSONL log file (overrides $SWARMIA_LOG_FILE and the default)")
	processCmd.Flags().BoolVar(&processBackground, "background", false, "skip if another run is in progress and print nothing (used by log-hook)")
	processCmd.Flags().BoolVar(&processWait, "wait", false, "wait for a run in progress rather than skipping, even with --background (used by log-hook at session end)")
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
// project, and its repository: the zero Repo if the project isn't in one (it
// may hold several), whose sessions are still processed. byAuthor limits each
// repository's candidate commits to the user's git email there.
func processOptions(logFlag string, byAuthor, wait bool) (report.ProcessOptions, gitrepo.Repo, error) {
	repo, _ := gitrepo.Find(projectDir())
	logPath, err := eventsPath(logFlag)
	if err != nil {
		return report.ProcessOptions{}, repo, err
	}
	opts := report.ProcessOptions{
		Options:  report.Options{FallbackRoot: repo.Root},
		LogPath:  logPath,
		StateDir: filepath.Dir(logPath),
		Wait:     wait,
		Now:      time.Now(),
	}
	if byAuthor {
		opts.AuthorEmail = authorEmail
	}
	return opts, repo, nil
}

// snapshotsDir is where log-hook keeps its snapshots around shell commands, in
// the state directory.
const snapshotsDir = "snapshots"

// backgroundLogSize is the log size at which log-hook folds it without waiting
// for the session to end.
const backgroundLogSize = 8 << 20

// runStartedStamp is touched in the state directory whenever a process run
// takes the lock; log-hook paces the runs it starts by it. A process run
// touches runFinishedStamp when it folds and attributes without an error,
// and runFailedStamp when it doesn't, for doctor. A background run's delivery
// errors don't count: they're in delivery.json.
const (
	runStartedStamp  = "run-started"
	runFinishedStamp = "run-finished"
	runFailedStamp   = "run-failed"
)

func markRunStarted(stateDir string, now time.Time) {
	touchStamp(stateDir, runStartedStamp, now)
}

// touchStamp sets the modification time of the file name in stateDir to now,
// creating it if needed.
func touchStamp(stateDir, name string, now time.Time) {
	path := filepath.Join(stateDir, name)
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

// startBackgroundProcess launches `swarmia-cli process --background`, detached
// so it outlives the hook and never delays the agent. With wait, it waits for a
// run in progress instead of skipping: that run may have read the log before
// the events that started this one. It's a variable so tests can observe it.
var startBackgroundProcess = func(logPath string, wait bool) {
	exe, err := os.Executable()
	if err != nil {
		logHookFailure(func() { errlog.Error("process_start_failed", "", err) })
		return
	}
	args := []string{"process", "--background", "--file", logPath}
	if wait {
		args = append(args, "--wait")
	}
	cmd := exec.Command(exe, args...)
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
