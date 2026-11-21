package cmd

import (
	"encoding/json"
	"fmt"

	"historic/internal/domain"
	"historic/internal/lifecycle"
	"historic/internal/syncer"

	"github.com/spf13/cobra"
)

func newFileStatusCommand() *cobra.Command {
	var jsonOutput, noSync bool
	command := &cobra.Command{
		Use:   "status <path> <status>",
		Short: "Set the status of one Markdown file",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			workspace, err := commandWorkspace()
			if err != nil {
				return writeCommandError(cmd, "status", jsonOutput, err)
			}
			next, err := domain.ParseStatus(args[1])
			if err != nil {
				return writeCommandError(cmd, "status", jsonOutput, err)
			}
			change, err := lifecycle.ChangeFileStatus(workspace, args[0], next)
			if err != nil {
				return writeCommandError(cmd, "status", jsonOutput, err)
			}
			var commit *lifecycle.AutoCommitResult
			if id, closed := closedTopicID(workspace, change.Path); closed {
				result := lifecycle.AutoCommitTopic(workspace, "status", id)
				commit = &result
			}
			response := fileStatusOutput{Command: "status", OK: true, Data: fileStatusData{
				ID: change.ID.String(), Title: change.Title, Previous: change.Previous.String(),
				Current: change.Current.String(), Path: change.Path, Updated: change.Updated, Commit: commit,
			}, Error: nil}
			if jsonOutput {
				if err := json.NewEncoder(cmd.OutOrStdout()).Encode(response); err != nil {
					return err
				}
			} else {
				if _, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s: %s → %s (%s)\n", change.ID, change.Path, change.Previous, change.Current, change.Updated); err != nil {
					return err
				}
				if err := writeAutoCommitHuman(cmd, commit); err != nil {
					return err
				}
			}
			// The hook rides the auto-commit: it only fires for a closed topic,
			// which is the only status path that commits.
			if commit != nil {
				runSyncHook(cmd, workspace, syncDisabled(noSync), syncer.OpTypeStatus, jsonOutput)
			}
			return nil
		},
	}
	command.Flags().BoolVar(&jsonOutput, "json", false, "output stable JSON")
	addNoSyncFlag(command, &noSync)
	return command
}

type fileStatusOutput struct {
	Command string         `json:"command"`
	OK      bool           `json:"ok"`
	Data    fileStatusData `json:"data"`
	Error   any            `json:"error"`
}

type fileStatusData struct {
	ID       string                      `json:"id"`
	Title    string                      `json:"title"`
	Previous string                      `json:"previous"`
	Current  string                      `json:"current"`
	Path     string                      `json:"path"`
	Updated  string                      `json:"updated"`
	Commit   *lifecycle.AutoCommitResult `json:"commit,omitempty"`
}
