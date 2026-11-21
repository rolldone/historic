package cmd

import (
	"encoding/json"
	"fmt"
	"strings"

	"historic/internal/config"
	"historic/internal/indexer"
	"historic/internal/syncer"

	"github.com/spf13/cobra"
)

func newDoctorCommand() *cobra.Command {
	var jsonOutput bool
	command := &cobra.Command{Use: "doctor", Short: "Diagnose Historic workspace compatibility", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		workspace, err := commandWorkspaceForRecovery()
		if err != nil {
			return writeCommandError(cmd, "doctor", jsonOutput, err)
		}
		diagnosis := indexer.Diagnose(workspace, Version)
		duplicates := diagnosis.DuplicateFileIDs
		if duplicates == nil {
			duplicates = make([]indexer.DuplicateFileID, 0)
		}
		data := doctorData{BinaryVersion: diagnosis.BinaryVersion, ExecutablePath: diagnosis.ExecutablePath, WorkspaceFormatVersion: diagnosis.WorkspaceFormat, CurrentIndexSchemaVersion: diagnosis.CurrentIndexSchema, RequiredIndexSchemaVersion: diagnosis.RequiredIndexSchema, Status: diagnosis.Status, MarkdownValid: diagnosis.MarkdownValid, IndexExists: diagnosis.IndexExists, Recommendation: diagnosis.Recommendation, AppVersionName: diagnosis.AppVersionName, AppVersionCode: diagnosis.AppVersionCode, StoredVersionName: diagnosis.StoredVersionName, StoredVersionCode: diagnosis.StoredVersionCode, CompatibilityAction: diagnosis.CompatibilityAction, DuplicateFileIDs: duplicates, Sync: doctorSyncInfo(workspace)}
		response := doctorOutput{Command: "doctor", OK: diagnosis.Status == "compatible", Data: data}
		if jsonOutput {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(response)
		}
		recommendation := diagnosis.Recommendation
		if diagnosis.CompatibilityAction == string(config.ActionMigrateWorkspace) {
			recommendation = recommendation + "; run historic upgrade"
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Status: %s\nBinary: %s (code %d)\nStored app: %s (code %d)\nWorkspace format: %d\nIndex schema: %d (required %d)\nCompatibility action: %s\nRecommendation: %s\n", data.Status, data.AppVersionName, data.AppVersionCode, data.StoredVersionName, data.StoredVersionCode, data.WorkspaceFormatVersion, data.CurrentIndexSchemaVersion, data.RequiredIndexSchemaVersion, data.CompatibilityAction, recommendation); err != nil {
			return err
		}
		if len(data.DuplicateFileIDs) == 0 {
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Duplicate FileIDs: none"); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Duplicate FileIDs: %d (scoped per topic; not an error)\n", len(data.DuplicateFileIDs)); err != nil {
				return err
			}
			for _, duplicate := range data.DuplicateFileIDs {
				topicIDs := make([]string, 0, len(duplicate.Topics))
				for _, topic := range duplicate.Topics {
					topicIDs = append(topicIDs, topic.TopicID)
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  file_id=%s storage=%s topics=%s\n", duplicate.FileID, duplicate.Storage, strings.Join(topicIDs, ",")); err != nil {
					return err
				}
			}
		}
		return writeDoctorSyncHuman(cmd, data.Sync)
	}}
	command.Flags().BoolVar(&jsonOutput, "json", false, "output stable JSON")
	return command
}

type doctorData struct {
	BinaryVersion              string `json:"binary_version"`
	ExecutablePath             string `json:"executable_path"`
	WorkspaceFormatVersion     int    `json:"workspace_format_version"`
	CurrentIndexSchemaVersion  int    `json:"current_index_schema_version"`
	RequiredIndexSchemaVersion int    `json:"required_index_schema_version"`
	Status                     string `json:"status"`
	MarkdownValid              bool   `json:"markdown_valid"`
	IndexExists                bool   `json:"index_exists"`
	Recommendation             string `json:"recommendation"`
	AppVersionName             string `json:"app_version_name"`
	AppVersionCode             int    `json:"app_version_code"`
	StoredVersionName          string `json:"stored_version_name"`
	StoredVersionCode          int    `json:"stored_version_code"`
	CompatibilityAction        string `json:"compatibility_action"`
	// DuplicateFileIDs reports the same FileID recorded in several topics.
	// Legal since index schema 8 (FileID is scoped per topic).
	DuplicateFileIDs []indexer.DuplicateFileID `json:"duplicate_file_ids"`
	// Sync is present only when the machine has credentials or the workspace is
	// bound, so doctor output stays byte-identical for users who never logged
	// in (zero-regression).
	Sync *doctorSyncData `json:"sync,omitempty"`
}
type doctorOutput struct {
	Command string     `json:"command"`
	OK      bool       `json:"ok"`
	Data    doctorData `json:"data"`
	Error   any        `json:"error"`
}

// doctorSyncData is the additive auth/binding block in doctor.
type doctorSyncData struct {
	LoggedIn          bool   `json:"logged_in"`
	ServiceURL        string `json:"service_url,omitempty"`
	Member            string `json:"member,omitempty"`
	TokenExpiresAt    string `json:"token_expires_at,omitempty"`
	Connected         bool   `json:"connected"`
	WorkspaceRemoteID uint64 `json:"workspace_remote_id,omitempty"`
	BindingID         string `json:"binding_id,omitempty"`
	BoundAt           string `json:"bound_at,omitempty"`
	PendingTopics     int    `json:"pending_topics"`
	MemberError       string `json:"member_error,omitempty"`
}

// doctorSyncInfo returns nil when this machine has neither credentials nor a
// binding, which keeps pre-F1 doctor output untouched. The check is local-only:
// doctor must not depend on the service being reachable.
func doctorSyncInfo(workspace config.Workspace) *doctorSyncData {
	paths, err := syncer.DefaultGlobalPaths()
	if err != nil {
		return nil
	}
	info := syncer.Check(workspace, paths, "", false)
	if !info.LoggedIn && !info.Connected {
		return nil
	}
	data := &doctorSyncData{
		LoggedIn:          info.LoggedIn,
		ServiceURL:        info.ServiceURL,
		Member:            syncMemberLabel(info.Member),
		TokenExpiresAt:    info.ExpiresAt,
		Connected:         info.Connected,
		WorkspaceRemoteID: info.Binding.WorkspaceRemoteID,
		BindingID:         info.Binding.BindingID,
		BoundAt:           formatBoundAt(info.Binding.BoundAt),
		PendingTopics:     info.PendingOps,
		MemberError:       info.MemberErr,
	}
	return data
}

// syncMemberLabel prefers the email (what the user recognises) and falls back
// to the numeric member id.
func syncMemberLabel(member syncer.Member) string {
	if email := strings.TrimSpace(member.Email); email != "" {
		return email
	}
	if member.ID != 0 {
		return memberLabel(member.ID)
	}
	return ""
}

// writeDoctorSyncHuman prints the sync block only when doctorSyncInfo produced
// one, so the classic doctor output is unchanged on unconnected machines.
func writeDoctorSyncHuman(cmd *cobra.Command, data *doctorSyncData) error {
	if data == nil {
		return nil
	}
	if data.LoggedIn {
		member := data.Member
		if member == "" {
			member = "(member tidak diketahui)"
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Auth: logged in as %s\n  service: %s\n", member, displayOrDash(data.ServiceURL)); err != nil {
			return err
		}
		if data.TokenExpiresAt != "" {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  access token expires: %s\n", data.TokenExpiresAt); err != nil {
				return err
			}
		}
		if data.MemberError != "" {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  warning: %s\n", data.MemberError); err != nil {
				return err
			}
		}
	} else {
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Auth: not logged in"); err != nil {
			return err
		}
	}
	if data.Connected {
		line := fmt.Sprintf("Binding: workspace %d (%s) bound %s", data.WorkspaceRemoteID, displayOrDash(data.BindingID), displayOrDash(data.BoundAt))
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), line); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  pending sync: %d topic\n", data.PendingTopics); err != nil {
			return err
		}
		return nil
	}
	_, err := fmt.Fprintln(cmd.OutOrStdout(), "Binding: not connected (run historic connect)")
	return err
}

var _ = config.WorkspaceFormatVersion
