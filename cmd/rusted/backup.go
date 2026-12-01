package main

import (
	"context"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/athenanetworks/rusted/internal/backup"
	"github.com/spf13/cobra"
)

func backupCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "backup",
		Short: "Run backups and view history",
	}
	c.AddCommand(backupRunCmd(), backupHistoryCmd())
	return c
}

func backupRunCmd() *cobra.Command {
	var all, verbose, raw, debug bool
	var cmdTimeout, idleTimeout time.Duration
	cmd := &cobra.Command{
		Use:   "run [NAME]",
		Short: "Back up a device (or --all enabled devices)",
		Long: "Back up one device, or every enabled one with --all.\n" +
			"\n" +
			"--cmd-timeout and --idle-timeout override the device's stored\n" +
			"timeouts just for this run, for a device that needs more room to\n" +
			"answer (a slow switch still printing \"Building configuration...\").\n" +
			"Leave them out to use the device's own (see 'device update').",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !all && len(args) != 1 {
				return fmt.Errorf("specify a device NAME or use --all")
			}
			if raw && all {
				return fmt.Errorf("--raw takes a single device NAME, not --all")
			}
			st, err := openStore()
			if err != nil {
				return err
			}
			defer st.Close()
			gs, err := openGit()
			if err != nil {
				return err
			}
			eng := backup.New(st, gs)
			if verbose {
				eng.Log = os.Stderr
			}
			if debug {
				eng.Debug = os.Stderr
			}
			if cmdTimeout < 0 || idleTimeout < 0 {
				return fmt.Errorf("--cmd-timeout and --idle-timeout must not be negative")
			}
			eng.CmdTimeout, eng.IdleTimeout = cmdTimeout, idleTimeout
			ctx := context.Background()

			if raw {
				out, err := eng.CaptureRaw(ctx, args[0])
				if err != nil {
					return err
				}
				_, err = fmt.Fprint(os.Stdout, out)
				return err
			}

			var results []*backup.Result
			if all {
				results, err = eng.BackupAll(ctx)
				if err != nil {
					return err
				}
			} else {
				r, err := eng.BackupDevice(ctx, args[0])
				if err != nil {
					return err
				}
				results = []*backup.Result{r}
			}

			tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "DEVICE\tSTATUS\tCOMMIT\tDETAIL")
			failed := 0
			for _, r := range results {
				commit := r.Commit
				if len(commit) > 8 {
					commit = commit[:8]
				}
				if r.Status == "failed" {
					failed++
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Device, r.Status, dash(commit), r.Message)
			}
			tw.Flush()
			if failed > 0 {
				// Repeat the failures on stderr so they survive a redirected stdout
				// (cron mails) and stand out in a long --all table.
				fmt.Fprintln(os.Stderr)
				for _, r := range results {
					if r.Status == "failed" {
						fmt.Fprintf(os.Stderr, "FAIL %s: %s\n", r.Device, r.Message)
					}
				}
				fmt.Fprintf(os.Stderr, "%d device(s) failed; see 'rusted backup history NAME' for details\n", failed)
				return fmt.Errorf("%d device(s) failed", failed)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "back up all enabled devices")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "print per-device progress to stderr")
	cmd.Flags().BoolVar(&raw, "raw", false, "print the unmasked capture to stdout instead of backing up (nothing is committed or recorded; output may contain secrets)")
	cmd.Flags().BoolVar(&debug, "debug", false, "trace device I/O to stderr (passwords are masked)")
	cmd.Flags().DurationVar(&cmdTimeout, "cmd-timeout", 0, "per-command timeout for this run (e.g. 120s); 0 = the device's setting")
	cmd.Flags().DurationVar(&idleTimeout, "idle-timeout", 0, "quiet period that ends an unrecognised prompt for this run (e.g. 2s); 0 = the device's setting")
	return cmd
}

func backupHistoryCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "history NAME",
		Short: "Show backup history for a device",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := openStore()
			if err != nil {
				return err
			}
			defer st.Close()
			runs, err := st.History(args[0], limit)
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "STARTED\tSTATUS\tBYTES\tCOMMIT\tDETAIL")
			for _, r := range runs {
				commit := r.Commit
				if len(commit) > 8 {
					commit = commit[:8]
				}
				fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n",
					r.StartedAt.Format("2006-01-02 15:04:05"), r.Status, r.Bytes, dash(commit), r.Message)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().IntVarP(&limit, "limit", "n", 20, "max rows to show (0 = all)")
	return cmd
}
