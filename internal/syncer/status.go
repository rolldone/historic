package syncer

import (
	"context"
	"errors"
	"os"

	"historic/internal/config"
)

// Info is the read-only snapshot `whoami`/`doctor` render: what the credential
// file holds, what the project is bound to, and how much is pending.
type Info struct {
	LoggedIn bool
	// ServiceURL is the effective base URL (flag/env/credential).
	ServiceURL string
	Member     Member
	ExpiresAt  string
	Connected  bool
	Binding    Binding
	// PendingOps counts topics not yet accepted by the service. It is derived
	// from the snapshot diff and is 0 when everything is already synced.
	PendingOps int
	// MemberErr is set when the live /api/auth/me call fails; the cached
	// identity is still reported.
	MemberErr string
}

// Check gathers local state without touching the network unless `live` is true.
func Check(workspace config.Workspace, paths GlobalPaths, serviceURL string, live bool) Info {
	info := Info{}
	credentials, err := LoadCredentials(paths)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			info.MemberErr = err.Error()
		}
	} else {
		info.LoggedIn = true
		info.Member = credentials.Member
		info.ServiceURL = DefaultServiceURL(serviceURL, &credentials)
		if !credentials.ExpiresAt.IsZero() {
			info.ExpiresAt = credentials.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z")
		}
	}
	if info.ServiceURL == "" {
		info.ServiceURL = DefaultServiceURL(serviceURL, nil)
	}

	if binding, bindErr := LoadBinding(workspace); bindErr == nil {
		info.Connected = true
		info.Binding = binding
	}

	if info.Connected {
		if current, scanErr := Scan(workspace); scanErr == nil {
			if previous, snapErr := LoadSnapshot(workspace); snapErr == nil {
				if delta, deltaErr := ComputeDelta(workspace, current, previous); deltaErr == nil {
					info.PendingOps = len(delta.Topics)
				}
			}
		}
	}

	if live && info.LoggedIn && info.ServiceURL != "" {
		ctx := context.Background()
		session, sessErr := OpenSessionWithService(paths, info.ServiceURL)
		if sessErr != nil {
			info.MemberErr = sessErr.Error()
			return info
		}
		var member Member
		callErr := session.Do(ctx, func(ctx context.Context, accessToken string) error {
			fetched, err := session.Client().Me(ctx, accessToken)
			if err != nil {
				return err
			}
			member = fetched
			return nil
		})
		if callErr != nil {
			info.MemberErr = callErr.Error()
			return info
		}
		info.Member = member
	}
	return info
}

// ManualSync runs the same delta logic as the write hook but reports a clear
// error when the workspace is not usable yet (manual sync is explicit, so a
// silent no-op would be confusing).
func ManualSync(ctx context.Context, workspace config.Workspace, paths GlobalPaths) (*Result, error) {
	if _, err := LoadCredentials(paths); errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("belum login; jalankan `historic login` lebih dulu")
	} else if err != nil {
		return nil, err
	}
	if _, err := LoadBinding(workspace); errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotConnected
	} else if err != nil {
		return nil, err
	}
	result, err := Run(ctx, workspace, paths, OpTypeManual)
	if err != nil {
		var syncErr *SyncError
		if errors.As(err, &syncErr) {
			return result, syncErr.Err
		}
		return result, err
	}
	return result, nil
}

// OpTypeManual is the manual `historic sync` operation label. The contract
// accepts save|close|status|delete|rebuild; a manual sync reports the same
// delta under `rebuild`, which is the workspace-wide, non-topic-scoped value.
const OpTypeManual = OpTypeRebuild
