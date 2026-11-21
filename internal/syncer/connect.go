package syncer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"historic/internal/config"
	"historic/internal/domain"
)

// Connect binds this project's workspace to a remote workspace. A repeated
// connect is idempotent: the service returns the same binding for the same
// fingerprint, and binding.json is rewritten with the returned values.
type ConnectResult struct {
	Binding           Binding
	CreatedNew        bool
	AlreadyBound      bool
	WorkspaceName     string
	WorkspaceRemoteID uint64
}

// ConnectOptions collects the flags of `historic connect`.
type ConnectOptions struct {
	// ServiceURL is the --service override; empty falls back to the creds/env.
	ServiceURL string
	// WorkspaceRemoteID is the explicit --workspace <id> target. nil lets the
	// service pick by name or create a new workspace.
	WorkspaceRemoteID *uint64
	// Name overrides the default slug of the project directory.
	Name string
}

// Connect performs the binding. It requires stored credentials because every
// bind endpoint is Bearer member.
func Connect(ctx context.Context, workspace config.Workspace, paths GlobalPaths, options ConnectOptions) (ConnectResult, error) {
	if _, err := LoadCredentials(paths); errors.Is(err, os.ErrNotExist) {
		return ConnectResult{}, errors.New("belum login; jalankan `historic login` lebih dulu")
	} else if err != nil {
		return ConnectResult{}, err
	}
	session, err := OpenSessionWithService(paths, options.ServiceURL)
	if err != nil {
		return ConnectResult{}, err
	}
	if session.Client().BaseURL == "" {
		return ConnectResult{}, errors.New("base URL service wajib: gunakan --service atau set HISTORIC_SERVICE_URL")
	}
	fingerprint, err := Fingerprint(paths)
	if err != nil {
		return ConnectResult{}, err
	}
	name := strings.TrimSpace(options.Name)
	if name == "" {
		name = defaultWorkspaceName(workspace)
	}

	var result BindResult
	err = session.Do(ctx, func(ctx context.Context, accessToken string) error {
		bound, bindErr := session.Client().Bind(ctx, accessToken, options.WorkspaceRemoteID, name, fingerprint)
		if bindErr != nil {
			return bindErr
		}
		result = bound
		return nil
	})
	if err != nil {
		return ConnectResult{}, err
	}

	binding := Binding{
		WorkspaceRemoteID: result.WorkspaceRemoteID,
		BindingID:         result.BindingID,
		BoundAt:           result.BoundAt,
		WorkspaceName:     result.Workspace.Name,
		ServiceURL:        session.Client().BaseURL,
	}
	if binding.BoundAt.IsZero() {
		binding.BoundAt = session.Client().now().UTC()
	}
	if err := SaveBinding(workspace, binding); err != nil {
		return ConnectResult{}, err
	}
	// A new binding invalidates the old snapshot: keep the files that describe
	// the previous remote out of the next delta.
	if previous, loadErr := LoadSnapshot(workspace); loadErr == nil && previous.WorkspaceRemoteID != binding.WorkspaceRemoteID {
		_ = SaveSnapshot(workspace, Snapshot{Topics: map[string]TopicState{}})
	}
	return ConnectResult{
		Binding:           binding,
		CreatedNew:        result.CreatedNew,
		AlreadyBound:      !result.CreatedNew,
		WorkspaceName:     result.Workspace.Name,
		WorkspaceRemoteID: result.WorkspaceRemoteID,
	}, nil
}

// Disconnect releases the binding and removes binding.json. A workspace with no
// binding is a successful no-op.
func Disconnect(ctx context.Context, workspace config.Workspace, paths GlobalPaths, serviceURL string) (Binding, bool, error) {
	binding, err := LoadBinding(workspace)
	if errors.Is(err, os.ErrNotExist) {
		return Binding{}, false, nil
	}
	if err != nil {
		return Binding{}, false, err
	}
	if credentials, credErr := LoadCredentials(paths); credErr == nil {
		session, sessErr := OpenSessionWithService(paths, serviceURL)
		if sessErr == nil {
			unbindErr := session.Do(ctx, func(ctx context.Context, accessToken string) error {
				return session.Client().Unbind(ctx, accessToken, binding.WorkspaceRemoteID, binding.BindingID)
			})
			if unbindErr != nil {
				var apiErr *APIError
				// 404 = already unbound server-side (or a stale binding file);
				// removing the local file is still the right end state.
				if !errors.As(unbindErr, &apiErr) || apiErr.Status != 404 {
					return binding, false, fmt.Errorf("unbind ke service gagal: %w", unbindErr)
				}
			}
		}
		_ = credentials
	}
	if err := RemoveBinding(workspace); err != nil {
		return binding, false, err
	}
	// Drop the snapshot so a later connect starts from a clean slate.
	_ = SaveSnapshot(workspace, Snapshot{Topics: map[string]TopicState{}})
	return binding, true, nil
}

// defaultWorkspaceName derives the workspace name from the project directory,
// matching what the service expects for a name-based bind.
func defaultWorkspaceName(workspace config.Workspace) string {
	base := strings.TrimSpace(filepath.Base(workspace.Root))
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = "workspace"
	}
	if slug, err := domain.SlugTitle(base); err == nil {
		return slug
	}
	return "workspace"
}
