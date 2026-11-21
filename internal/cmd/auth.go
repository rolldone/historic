package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"historic/internal/config"
	"historic/internal/syncer"

	"github.com/spf13/cobra"
)

func newLoginCommand() *cobra.Command {
	var jsonOutput bool
	var serviceURL, deviceName string
	command := &cobra.Command{
		Use:   "login",
		Short: "Log in to the Historic service with a device code",
		Long: "Start a device flow against the Historic service, show the user code, " +
			"and store the resulting tokens in ~/.historic/auth.json (0600). " +
			"The base URL comes from --service, then HISTORIC_SERVICE_URL.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := syncer.DefaultGlobalPaths()
			if err != nil {
				return writeCommandError(cmd, "login", jsonOutput, err)
			}
			// In --json mode the human instructions go to stderr so stdout stays
			// a single parseable envelope.
			notifyOut := cmd.OutOrStdout()
			if jsonOutput {
				notifyOut = cmd.ErrOrStderr()
			}
			credentials, loginErr := syncer.Login(cmd.Context(), paths, syncer.LoginOptions{
				ServiceURL: serviceURL,
				DeviceName: deviceName,
				Notify: func(start syncer.DeviceStart) {
					_, _ = fmt.Fprintf(notifyOut, "Buka %s lalu masukkan kode: %s\n", start.VerificationURL, start.UserCode)
				},
				Status: func(message string) {
					_, _ = fmt.Fprintln(notifyOut, message)
				},
				OpenBrowser: openBrowser,
				Timeout:     15 * time.Minute,
			})
			if loginErr != nil {
				return writeCommandError(cmd, "login", jsonOutput, loginErr)
			}
			data := loginData{Member: credentials.Member.ID, Email: credentials.Member.Email, ServiceURL: credentials.ServiceURL, ExpiresAt: credentials.ExpiresAt.UTC().Format(time.RFC3339)}
			if jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(commandEnvelope("login", data, nil))
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "login: %s (member %s) di %s\n", data.Email, memberLabel(data.Member), data.ServiceURL)
			return err
		},
	}
	command.Flags().BoolVar(&jsonOutput, "json", false, "output stable JSON")
	command.Flags().StringVar(&serviceURL, "service", "", "base URL service (default: HISTORIC_SERVICE_URL)")
	command.Flags().StringVar(&deviceName, "name", "", "nama perangkat yang tampil di halaman persetujuan")
	return command
}

func newLogoutCommand() *cobra.Command {
	var jsonOutput bool
	command := &cobra.Command{
		Use:   "logout",
		Short: "Revoke the stored refresh token and remove local credentials",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := syncer.DefaultGlobalPaths()
			if err != nil {
				return writeCommandError(cmd, "logout", jsonOutput, err)
			}
			revoked, logoutErr := syncer.Logout(cmd.Context(), paths)
			if logoutErr != nil {
				return writeCommandError(cmd, "logout", jsonOutput, logoutErr)
			}
			if jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(commandEnvelope("logout", map[string]any{"revoked": revoked, "logged_in": false}, nil))
			}
			if !revoked {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "logout: tidak ada kredensial tersimpan")
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "logout: refresh token dicabut, kredensial lokal dihapus")
			return err
		},
	}
	command.Flags().BoolVar(&jsonOutput, "json", false, "output stable JSON")
	return command
}

func newWhoamiCommand() *cobra.Command {
	var jsonOutput bool
	var serviceURL string
	command := &cobra.Command{
		Use:   "whoami",
		Short: "Show the logged-in member and this workspace's binding",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := syncer.DefaultGlobalPaths()
			if err != nil {
				return writeCommandError(cmd, "whoami", jsonOutput, err)
			}
			workspace, workspaceErr := commandWorkspaceForRecovery()
			if workspaceErr != nil {
				// whoami is useful outside a workspace too: report the account
				// only.
				workspace = config.Workspace{}
			}
			info := syncer.Check(workspace, paths, serviceURL, true)
			if !info.LoggedIn {
				message := "belum login; jalankan `historic login`"
				if info.MemberErr != "" {
					message = message + ": " + info.MemberErr
				}
				return writeCommandError(cmd, "whoami", jsonOutput, errors.New(message))
			}
			data := whoamiData{
				Member: info.Member.ID, Email: info.Member.Email, ServiceURL: info.ServiceURL,
				ExpiresAt: info.ExpiresAt, Connected: info.Connected,
				WorkspaceRemoteID: info.Binding.WorkspaceRemoteID, BindingID: info.Binding.BindingID,
				BoundAt: formatBoundAt(info.Binding.BoundAt), WorkspaceName: info.Binding.WorkspaceName,
				PendingTopics: info.PendingOps,
			}
			if info.MemberErr != "" {
				data.Warning = info.MemberErr
			}
			if jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(commandEnvelope("whoami", data, nil))
			}
			out := cmd.OutOrStdout()
			if _, err := fmt.Fprintf(out, "member: %s (%s)\nservice: %s\n", data.Email, memberLabel(data.Member), data.ServiceURL); err != nil {
				return err
			}
			if data.Warning != "" {
				if _, err := fmt.Fprintf(out, "warning: %s\n", data.Warning); err != nil {
					return err
				}
			}
			if !data.Connected {
				_, err = fmt.Fprintln(out, "connect: belum (jalankan `historic connect`)")
				return err
			}
			_, err = fmt.Fprintf(out, "connect: workspace %d (%s), binding %s, sejak %s, %d topic menunggu sync\n",
				data.WorkspaceRemoteID, displayOrDash(data.WorkspaceName), data.BindingID, data.BoundAt, data.PendingTopics)
			return err
		},
	}
	command.Flags().BoolVar(&jsonOutput, "json", false, "output stable JSON")
	command.Flags().StringVar(&serviceURL, "service", "", "base URL service (default: tersimpan saat login)")
	return command
}

func newConnectCommand() *cobra.Command {
	var jsonOutput bool
	var serviceURL, workspaceName, workspaceFlag string
	command := &cobra.Command{
		Use:   "connect",
		Short: "Bind this workspace to the Historic service",
		Long: "Bind the local .historic workspace to a remote workspace owned by the " +
			"logged-in member. The fingerprint is stable per installation, so repeating " +
			"connect is idempotent: the service returns the same binding.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			workspace, err := commandWorkspaceForRecovery()
			if err != nil {
				return writeCommandError(cmd, "connect", jsonOutput, err)
			}
			paths, err := syncer.DefaultGlobalPaths()
			if err != nil {
				return writeCommandError(cmd, "connect", jsonOutput, err)
			}
			options := syncer.ConnectOptions{ServiceURL: serviceURL, Name: workspaceName}
			if strings.TrimSpace(workspaceFlag) != "" {
				remoteID, selectorName, parseErr := parseWorkspaceSelector(workspaceFlag)
				if parseErr != nil {
					return writeCommandError(cmd, "connect", jsonOutput, parseErr)
				}
				options.WorkspaceRemoteID = remoteID
				if selectorName != "" {
					// A name selector replaces the default project slug.
					options.Name = selectorName
				}
			}
			result, connectErr := syncer.Connect(cmd.Context(), workspace, paths, options)
			if connectErr != nil {
				return writeCommandError(cmd, "connect", jsonOutput, connectErr)
			}
			data := connectData{
				WorkspaceRemoteID: result.WorkspaceRemoteID, BindingID: result.Binding.BindingID,
				CreatedNew: result.CreatedNew, BoundAt: formatBoundAt(result.Binding.BoundAt),
				WorkspaceName: result.WorkspaceName, Path: workspace.RelativePath(syncer.BindingPath(workspace)),
			}
			if jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(commandEnvelope("connect", data, nil))
			}
			created := "workspace terpilih"
			if data.CreatedNew {
				created = "workspace baru dibuat"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "connect: workspace %d (%s), binding %s — %s\n", data.WorkspaceRemoteID, displayOrDash(data.WorkspaceName), data.BindingID, created)
			return err
		},
	}
	command.Flags().BoolVar(&jsonOutput, "json", false, "output stable JSON")
	command.Flags().StringVar(&serviceURL, "service", "", "base URL service (default: tersimpan saat login)")
	command.Flags().StringVar(&workspaceName, "name", "", "nama workspace remote (default: slug direktori proyek)")
	command.Flags().StringVar(&workspaceFlag, "workspace", "", "workspace remote id atau nama yang sudah ada")
	return command
}

func newDisconnectCommand() *cobra.Command {
	var jsonOutput bool
	var serviceURL string
	command := &cobra.Command{
		Use:   "disconnect",
		Short: "Release this workspace's binding",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			workspace, err := commandWorkspaceForRecovery()
			if err != nil {
				return writeCommandError(cmd, "disconnect", jsonOutput, err)
			}
			paths, err := syncer.DefaultGlobalPaths()
			if err != nil {
				return writeCommandError(cmd, "disconnect", jsonOutput, err)
			}
			binding, removed, disconnectErr := syncer.Disconnect(cmd.Context(), workspace, paths, serviceURL)
			if disconnectErr != nil {
				return writeCommandError(cmd, "disconnect", jsonOutput, disconnectErr)
			}
			data := disconnectData{Removed: removed, WorkspaceRemoteID: binding.WorkspaceRemoteID, BindingID: binding.BindingID}
			if jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(commandEnvelope("disconnect", data, nil))
			}
			if !removed {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "disconnect: workspace belum terhubung")
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "disconnect: binding %s untuk workspace %d dilepas\n", data.BindingID, data.WorkspaceRemoteID)
			return err
		},
	}
	command.Flags().BoolVar(&jsonOutput, "json", false, "output stable JSON")
	command.Flags().StringVar(&serviceURL, "service", "", "base URL service (default: tersimpan saat login)")
	return command
}

func newSyncCommand() *cobra.Command {
	var jsonOutput, dryRun bool
	command := &cobra.Command{
		Use:   "sync",
		Short: "Sync the pending delta to the Historic service",
		Long: "Send the same delta the write hook sends, without performing a write " +
			"operation. Use it to retry after a failure or to confirm a workspace is " +
			"fully synced.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			workspace, err := commandWorkspace()
			if err != nil {
				return writeCommandError(cmd, "sync", jsonOutput, err)
			}
			paths, err := syncer.DefaultGlobalPaths()
			if err != nil {
				return writeCommandError(cmd, "sync", jsonOutput, err)
			}
			if dryRun {
				return writeSyncPlan(cmd, jsonOutput, workspace)
			}
			result, syncErr := syncer.ManualSync(cmd.Context(), workspace, paths)
			if syncErr != nil {
				return writeCommandError(cmd, "sync", jsonOutput, syncErr)
			}
			data := syncData{}
			if result != nil {
				data = syncData{OpID: result.OpID, OpType: result.OpType, Topics: result.Topics, Files: result.Files, Duplicate: result.Duplicate}
			}
			if jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(commandEnvelope("sync", data, nil))
			}
			if result == nil {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "sync: tidak ada perubahan untuk dikirim")
				return err
			}
			verb := "synced"
			if result.Duplicate {
				verb = "synced (duplicate)"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s: %d topic, %d file (op_id %s)\n", verb, result.Topics, result.Files, result.OpID)
			return err
		},
	}
	command.Flags().BoolVar(&jsonOutput, "json", false, "output stable JSON")
	command.Flags().BoolVar(&dryRun, "dry-run", false, "print the pending delta without sending it")
	return command
}

// writeSyncPlan renders the pending delta for `sync --dry-run`.
func writeSyncPlan(cmd *cobra.Command, jsonOutput bool, workspace config.Workspace) error {
	current, err := syncer.Scan(workspace)
	if err != nil {
		return writeCommandError(cmd, "sync", jsonOutput, err)
	}
	previous, err := syncer.LoadSnapshot(workspace)
	if err != nil {
		return writeCommandError(cmd, "sync", jsonOutput, err)
	}
	delta, err := syncer.ComputeDelta(workspace, current, previous)
	if err != nil {
		return writeCommandError(cmd, "sync", jsonOutput, err)
	}
	type filePlan struct {
		Path    string `json:"path"`
		Status  string `json:"status"`
		Deleted bool   `json:"deleted,omitempty"`
	}
	type topicPlan struct {
		ID      string     `json:"id"`
		Title   string     `json:"title,omitempty"`
		Status  string     `json:"status,omitempty"`
		Deleted bool       `json:"deleted,omitempty"`
		Files   []filePlan `json:"files"`
	}
	topics := make([]topicPlan, 0, len(delta.Topics))
	for _, topic := range delta.Topics {
		files := make([]filePlan, 0, len(topic.Files))
		for _, file := range topic.Files {
			files = append(files, filePlan{Path: file.Path, Status: file.Status, Deleted: file.Deleted})
		}
		topics = append(topics, topicPlan{ID: topic.ID, Title: topic.Title, Status: topic.Status, Deleted: topic.Deleted, Files: files})
	}
	if jsonOutput {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(commandEnvelope("sync", map[string]any{"dry_run": true, "topics": topics}, nil))
	}
	if len(topics) == 0 {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "sync: tidak ada perubahan untuk dikirim")
		return err
	}
	out := cmd.OutOrStdout()
	for _, topic := range topics {
		if topic.Deleted {
			if _, err := fmt.Fprintf(out, "%s (deleted)\n", topic.ID); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(out, "%s %s\n", topic.ID, topic.Title); err != nil {
			return err
		}
		for _, file := range topic.Files {
			if _, err := fmt.Fprintf(out, "  %-9s %s\n", file.Status, file.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

func commandEnvelope(command string, data any, errValue any) map[string]any {
	return map[string]any{"command": command, "ok": errValue == nil, "data": data, "error": errValue}
}

// parseWorkspaceSelector accepts a numeric remote id or a workspace name. An id
// is returned as a pointer; a name is returned separately so the caller can send
// it as the bind `name` (the service resolves or creates it).
func parseWorkspaceSelector(value string) (*uint64, string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil, "", nil
	}
	if isAllDigits(trimmed) {
		var id uint64
		if _, err := fmt.Sscan(trimmed, &id); err != nil || id == 0 {
			return nil, "", fmt.Errorf("--workspace %q bukan id workspace yang valid", value)
		}
		return &id, "", nil
	}
	return nil, trimmed, nil
}

func isAllDigits(value string) bool {
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return value != ""
}

// openBrowser makes a best-effort attempt to open the verification URL. Failure
// is expected on headless machines and is never fatal.
func openBrowser(url string) error {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("open", url)
	case "windows":
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		command = exec.Command("xdg-open", url)
	}
	command.Stdout = nil
	command.Stderr = nil
	if err := command.Start(); err != nil {
		return err
	}
	go func() { _ = command.Wait() }()
	return nil
}

func memberLabel(id uint64) string {
	if id == 0 {
		return "id tidak tersedia"
	}
	return fmt.Sprintf("%d", id)
}

func displayOrDash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}

func formatBoundAt(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

type loginData struct {
	Member     uint64 `json:"member"`
	Email      string `json:"email"`
	ServiceURL string `json:"service_url"`
	ExpiresAt  string `json:"expires_at"`
}

type whoamiData struct {
	Member            uint64 `json:"member"`
	Email             string `json:"email"`
	ServiceURL        string `json:"service_url"`
	ExpiresAt         string `json:"expires_at,omitempty"`
	Connected         bool   `json:"connected"`
	WorkspaceRemoteID uint64 `json:"workspace_remote_id,omitempty"`
	WorkspaceName     string `json:"workspace_name,omitempty"`
	BindingID         string `json:"binding_id,omitempty"`
	BoundAt           string `json:"bound_at,omitempty"`
	PendingTopics     int    `json:"pending_topics"`
	Warning           string `json:"warning,omitempty"`
}

type connectData struct {
	WorkspaceRemoteID uint64 `json:"workspace_remote_id"`
	WorkspaceName     string `json:"workspace_name,omitempty"`
	BindingID         string `json:"binding_id"`
	BoundAt           string `json:"bound_at"`
	CreatedNew        bool   `json:"created_new"`
	Path              string `json:"path"`
}

type disconnectData struct {
	Removed           bool   `json:"removed"`
	WorkspaceRemoteID uint64 `json:"workspace_remote_id,omitempty"`
	BindingID         string `json:"binding_id,omitempty"`
}

type syncData struct {
	OpID      string `json:"op_id,omitempty"`
	OpType    string `json:"op_type,omitempty"`
	Topics    int    `json:"topics"`
	Files     int    `json:"files"`
	Duplicate bool   `json:"duplicate,omitempty"`
}
