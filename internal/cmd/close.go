package cmd

import (
	"encoding/json"
	"fmt"

	"historic/internal/domain"
	"historic/internal/lifecycle"
	"historic/internal/syncer"
	"historic/internal/tui"

	"github.com/spf13/cobra"
)

func newCloseCommand() *cobra.Command {
	var jsonOutput, all, force, noSync bool
	command := &cobra.Command{
		Use:   "close [id] [--all]",
		Short: "Close one or all open topics",
		Long:  "Close one open topic, or every open topic with --all. Use --force to close even when the closed copy holds newer content for a managed file.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if all && len(args) > 0 {
				return writeCommandError(cmd, "close", jsonOutput, fmt.Errorf("--all cannot be combined with a topic ID"))
			}
			skipSync := syncDisabled(noSync)
			options := lifecycle.WriteOptions{Force: force}
			if len(args) == 1 && args[0] != "all" {
				return runStorageCommand(cmd, storageCommandOptions{Name: "close", JSONOutput: jsonOutput, AutoCommit: true, SyncOpType: syncer.OpTypeClose, SkipSync: skipSync}, args[0], func(service lifecycle.Service, id domain.ID) (lifecycle.Change, error) {
					return service.CloseWithOptions(id, options)
				})
			}
			if len(args) == 1 && args[0] == "all" {
				all = true
			}
			workspace, err := commandWorkspace()
			if err != nil {
				return writeCommandError(cmd, "close", jsonOutput, err)
			}
			service := lifecycle.NewService(workspace)
			if !all {
				if jsonOutput {
					return writeCommandError(cmd, "close", true, fmt.Errorf("topic ID or --all is required with --json"))
				}
				selected, pickErr := tui.PickTopic(workspace, tui.TopicPickerOptions{Input: cmd.InOrStdin(), Output: cmd.OutOrStdout()})
				if pickErr != nil {
					return pickErr
				}
				if selected == nil {
					return nil
				}
				return runStorageCommand(cmd, storageCommandOptions{Name: "close", AutoCommit: true, SyncOpType: syncer.OpTypeClose, SkipSync: skipSync}, selected.ID, func(service lifecycle.Service, id domain.ID) (lifecycle.Change, error) {
					return service.CloseWithOptions(id, options)
				})
			}
			result, closeErr := service.CloseAllWithOptions(options)
			var commit *lifecycle.AutoCommitResult
			if closeErr == nil {
				change := lifecycle.AutoCommitAll(workspace, "close")
				commit = &change
			}
			response := struct {
				Command string               `json:"command"`
				OK      bool                 `json:"ok"`
				Data    closeAllResponseData `json:"data"`
				Error   any                  `json:"error"`
			}{Command: "close", OK: closeErr == nil, Data: closeAllResponseData{CloseAllResult: result, Commit: commit}}
			if closeErr != nil {
				response.Error = closeErr.Error()
			}
			if jsonOutput {
				if encodeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(response); encodeErr != nil {
					return encodeErr
				}
			} else {
				if err := writeCloseAllHuman(cmd, result); err != nil {
					return err
				}
				if err := writeAutoCommitHuman(cmd, commit); err != nil {
					return err
				}
			}
			if closeErr != nil {
				return SilentError{Err: closeErr}
			}
			runSyncHook(cmd, workspace, skipSync, syncer.OpTypeClose, jsonOutput)
			return nil
		},
	}
	command.Flags().BoolVar(&jsonOutput, "json", false, "output stable JSON")
	command.Flags().BoolVar(&all, "all", false, "close all open topics")
	command.Flags().BoolVar(&force, "force", false, "close even when the closed copy is newer for a managed file")
	addNoSyncFlag(command, &noSync)
	return command
}

// storageCommandOptions keeps runStorageCommand's many knobs readable; open and
// close differ only in the move function, auto-commit and the sync hook.
type storageCommandOptions struct {
	Name       string
	JSONOutput bool
	// AutoCommit runs the internal auto-commit for the moved topic.
	AutoCommit bool
	// SyncOpType labels the post-commit sync op. Empty disables the hook.
	SyncOpType string
	SkipSync   bool
}

func runStorageCommand(cmd *cobra.Command, options storageCommandOptions, value string, move func(lifecycle.Service, domain.ID) (lifecycle.Change, error)) error {
	name, jsonOutput := options.Name, options.JSONOutput
	workspace, err := commandWorkspace()
	if err != nil {
		return writeCommandError(cmd, name, jsonOutput, err)
	}
	id, err := domain.ParseTopicIdentity(value)
	if err != nil {
		return writeCommandError(cmd, name, jsonOutput, err)
	}
	change, err := move(lifecycle.NewService(workspace), id)
	if err != nil {
		return writeCommandError(cmd, name, jsonOutput, err)
	}
	var commit *lifecycle.AutoCommitResult
	if options.AutoCommit {
		result := lifecycle.AutoCommitTopic(workspace, name, id)
		commit = &result
	}
	data := lifecycleData{ID: change.ID.String(), Title: change.Title, Previous: change.Previous.String(), Current: change.Current.String(), Path: change.Path, Storage: change.Storage.String(), PreviousStorage: change.PreviousStorage.String(), Archived: change.Archived, Commit: commit}
	if jsonOutput {
		if err := json.NewEncoder(cmd.OutOrStdout()).Encode(lifecycleOutput{Command: name, OK: true, Data: data}); err != nil {
			return err
		}
	} else {
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s: [%s] → [%s]\n", change.ID, change.Title, change.PreviousStorage, change.Storage); err != nil {
			return err
		}
		if err := writeAutoCommitHuman(cmd, commit); err != nil {
			return err
		}
	}
	if options.SyncOpType != "" {
		runSyncHook(cmd, workspace, options.SkipSync, options.SyncOpType, jsonOutput)
	}
	return nil
}

func writeCloseAllHuman(cmd *cobra.Command, result lifecycle.CloseAllResult) error {
	for _, item := range result.Succeeded {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "closed %s %s: %s\n", item.ID, item.Title, item.Path); err != nil {
			return err
		}
	}
	for _, item := range result.Failed {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "failed %s: %s: %s\n", item.ID, item.Path, item.Error); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "close all: total %d, closed %d, failed %d\n", result.Total, result.Closed, result.FailedCount)
	return err
}
