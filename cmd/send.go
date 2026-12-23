package cmd

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/swarmia/swarmia-cli/internal/config"
	"github.com/swarmia/swarmia-cli/internal/deliver"
	"github.com/swarmia/swarmia-cli/internal/errlog"
	"github.com/swarmia/swarmia-cli/internal/report"
)

var (
	sendFile   string
	sendDryRun bool
	sendAll    bool
)

var sendCmd = &cobra.Command{
	Use:   "send",
	Short: "Deliver changed sessions to Swarmia now",
	Long: "send brings the session store up to date (as `process` does) and delivers every\n" +
		"session whose payload changed since it was last delivered, ignoring the usual\n" +
		"throttling and any backoff after failures. What is sent for each session is\n" +
		"exactly what `report --json` prints. With --all it sends every session stored\n" +
		"for this repository (or this directory, outside one) again, changed or not.\n" +
		"That is rarely needed; Swarmia support may ask you to run it.\n\n" +
		"It needs a token (see `swarmia-cli config`). Background runs deliver on their\n" +
		"own, so this is for trying things out or catching up.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		opts, repo, err := processOptions(sendFile, true, true)
		if err != nil {
			return err
		}
		cfg, err := config.Load(configDir(repo.Root))
		if err != nil {
			return err
		}
		errlog.Setup(errlog.Dir(opts.LogPath), "send", version)
		if cfg.Token == "" && !sendDryRun {
			return fmt.Errorf("no token configured; see `swarmia-cli config`")
		}
		if w := cfg.TokenWarning(); w != "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s.\n", w)
		}
		if !sendDryRun { // as process does: log-hook times a session's resend by it
			opts.Locked = func() { markRunStarted(opts.StateDir, opts.Now) }
		}
		var outcome deliver.Outcome
		var pending int
		opts.AfterAttribute = func(sessions []*report.Session) error {
			dopts := deliveryOptions(cfg, opts, true)
			dopts.All = sendAll
			if sendDryRun {
				pending = deliver.Pending(sessions, dopts)
				return nil
			}
			outcome, err = deliver.Deliver(sessions, dopts)
			logDeliveryError(err)
			if err != nil && outcome.Sent > 0 {
				err = fmt.Errorf("sent %d session(s) to %s, then: %w", outcome.Sent, cfg.Endpoint, err)
			}
			if err != nil && sendAll && !errors.Is(err, deliver.ErrUpgradeRequired) {
				// Unchanged sessions that didn't go out aren't sent by background runs.
				err = fmt.Errorf("%w; run `send --all` again to send the rest", err)
			}
			return err
		}
		if _, err := report.Process(opts); err != nil {
			return err
		}
		if sendDryRun {
			fmt.Fprintf(out, "%d session(s) would be sent to %s (see `swarmia-cli report --json`)\n", pending, cfg.Endpoint)
			return nil
		}
		fmt.Fprintf(out, "sent %d session(s) to %s", outcome.Sent, cfg.Endpoint)
		if outcome.Rejected > 0 {
			fmt.Fprintf(out, " (%d rejected)", outcome.Rejected)
		}
		fmt.Fprintln(out)
		if w := upgradeWarning(opts.StateDir); w != "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", w)
		}
		if sendAll && outcome.Unanswered > 0 {
			return fmt.Errorf("Swarmia didn't confirm %d session(s); run `send --all` again to send them", outcome.Unanswered)
		}
		return nil
	},
}

func init() {
	sendCmd.Flags().StringVar(&sendFile, "file", "", "path to the JSONL log file (overrides $SWARMIA_LOG_FILE and the default)")
	sendCmd.Flags().BoolVar(&sendDryRun, "dry-run", false, "only report how many sessions would be sent")
	sendCmd.Flags().BoolVar(&sendAll, "all", false, "send every session stored for this repository or directory again, even unchanged ones")
	rootCmd.AddCommand(sendCmd)
}
