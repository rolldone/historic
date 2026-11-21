package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"

	"historic/internal/config"
	"historic/internal/syncer"

	"github.com/spf13/cobra"
)

// histSyncDisabledEnv is the session-wide opt-out (KEPUTUSAN #3). The per-command
// flag is `--no-sync`; either one suppresses every outgoing request.
const histSyncDisabledEnv = "HISTORIC_NO_SYNC"

// syncDisabled reports whether this run must not sync. Neither source can
// re-enable sync, so the flag and the environment only ever disable.
func syncDisabled(flag bool) bool {
	if flag {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv(histSyncDisabledEnv))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// addNoSyncFlag registers the per-command opt-out used by write commands that
// trigger the auto-commit hook.
func addNoSyncFlag(command *cobra.Command, target *bool) {
	command.Flags().BoolVar(target, "no-sync", false, "skip syncing this operation to the connected service")
}

// runSyncHook sends the post-write delta. It never fails the calling command: a
// sync problem becomes a stderr warning, matching the auto-commit precedent.
//
// Skip rules, in order:
//   - --no-sync or HISTORIC_NO_SYNC: silent.
//   - not logged in, or workspace not connected: silent (zero-regression).
//   - nothing changed since the last snapshot: silent.
//
// quiet is set for --json output: the success line is human-only so stdout stays
// a single parseable envelope. Warnings always go to stderr.
func runSyncHook(cmd *cobra.Command, workspace config.Workspace, skip bool, opType string, quiet bool) {
	if skip {
		return
	}
	paths, err := syncer.DefaultGlobalPaths()
	if err != nil {
		// Without a resolvable home directory there is nowhere to read
		// credentials from, which is the same as "not logged in".
		return
	}
	result, syncErr := syncer.Run(context.Background(), workspace, paths, opType)
	if syncErr != nil {
		if result == nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "sync warning (tidak fatal): %v\n", syncErr)
		} else {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "sync warning (tidak fatal): %v — %d topic belum terkirim, akan dikirim pada operasi berikutnya\n", syncErr, result.Topics)
		}
		return
	}
	if result == nil || quiet {
		return
	}
	verb := "synced"
	if result.Duplicate {
		verb = "synced (duplicate)"
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s: %d topic, %d file (op_id %s)\n", verb, result.Topics, result.Files, result.OpID)
}
