package syncer

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Global directory layout (KEPUTUSAN #1): tokens and the installation
// fingerprint live once per machine under ~/.historic/, while the binding stays
// per project in .historic/.sync/.
const (
	// GlobalDirName is the per-user directory holding credentials.
	GlobalDirName = ".historic"
	// AuthFileName holds the token set (chmod 0600).
	AuthFileName = "auth.json"
	// FingerprintFileName holds the stable installation identity.
	FingerprintFileName = "fingerprint"

	globalDirMode  = 0o700
	globalFileMode = 0o600
)

// SyncDirName is the per-project sync directory under `.historic/`.
const SyncDirName = ".sync"

// BindingFileName, SnapshotFileName and OpIDFileName are the per-project sync
// artifacts. Only the snapshot and the pending op id carry state.
const (
	BindingFileName  = "binding.json"
	SnapshotFileName = "snapshot.json"
	OpIDFileName     = "pending-op.json"
)

// Credentials is the stored token set for the service. It never carries the
// service base URL separately from the binding, so `login --service` is the only
// place the URL is chosen.
type Credentials struct {
	ServiceURL   string    `json:"service_url"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	Member       Member    `json:"member"`
	ExpiresAt    time.Time `json:"expires_at"`
	// CreatedAt records when this credential set was stored, for `whoami`.
	CreatedAt time.Time `json:"created_at"`
}

// Member is the public identity returned by /api/auth/me and device/token.
type Member struct {
	ID        uint64 `json:"id"`
	Email     string `json:"email"`
	CreatedAt string `json:"created_at,omitempty"`
}

// GlobalPaths resolves the global credential directory. HISTORIC_HOME overrides
// the default so tests never touch the real $HOME.
type GlobalPaths struct {
	Dir         string
	AuthFile    string
	Fingerprint string
}

// DefaultGlobalPaths returns ~/.historic paths, honouring HISTORIC_HOME.
func DefaultGlobalPaths() (GlobalPaths, error) {
	home := strings.TrimSpace(os.Getenv("HISTORIC_HOME"))
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return GlobalPaths{}, fmt.Errorf("resolve home directory: %w", err)
		}
	}
	dir := filepath.Join(home, GlobalDirName)
	return GlobalPaths{
		Dir:         dir,
		AuthFile:    filepath.Join(dir, AuthFileName),
		Fingerprint: filepath.Join(dir, FingerprintFileName),
	}, nil
}

// EnsureGlobalDir creates ~/.historic with 0700, tightening an existing
// directory whose mode drifted.
func EnsureGlobalDir(paths GlobalPaths) error {
	if err := os.MkdirAll(paths.Dir, globalDirMode); err != nil {
		return fmt.Errorf("create %s: %w", paths.Dir, err)
	}
	if err := os.Chmod(paths.Dir, globalDirMode); err != nil {
		return fmt.Errorf("secure %s: %w", paths.Dir, err)
	}
	return nil
}

// LoadCredentials reads auth.json. A missing file reports os.ErrNotExist so
// callers can treat "not logged in" as a normal state.
func LoadCredentials(paths GlobalPaths) (Credentials, error) {
	input, err := os.ReadFile(paths.AuthFile)
	if err != nil {
		return Credentials{}, err
	}
	var credentials Credentials
	if err := json.Unmarshal(input, &credentials); err != nil {
		return Credentials{}, fmt.Errorf("parse %s: %w", paths.AuthFile, err)
	}
	return credentials, nil
}

// SaveCredentials writes auth.json atomically with 0600 permissions.
func SaveCredentials(paths GlobalPaths, credentials Credentials) error {
	if err := EnsureGlobalDir(paths); err != nil {
		return err
	}
	input, err := json.MarshalIndent(credentials, "", "  ")
	if err != nil {
		return fmt.Errorf("encode credentials: %w", err)
	}
	input = append(input, '\n')
	temporary, err := os.CreateTemp(paths.Dir, ".auth-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary credentials: %w", err)
	}
	name := temporary.Name()
	defer func() { _ = os.Remove(name) }()
	if err := temporary.Chmod(globalFileMode); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("secure temporary credentials: %w", err)
	}
	if _, err := temporary.Write(input); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write temporary credentials: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close temporary credentials: %w", err)
	}
	if err := os.Rename(name, paths.AuthFile); err != nil {
		return fmt.Errorf("replace %s: %w", paths.AuthFile, err)
	}
	return nil
}

// RemoveCredentials deletes auth.json. A missing file is not an error so
// logout and a failed refresh stay idempotent.
func RemoveCredentials(paths GlobalPaths) error {
	if err := os.Remove(paths.AuthFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", paths.AuthFile, err)
	}
	return nil
}

// Fingerprint returns the stable installation identity, creating it once. Per
// Kontrak v1 rule 1 it is sent on every bind and ingest, so it must not change
// between runs.
func Fingerprint(paths GlobalPaths) (string, error) {
	if input, err := os.ReadFile(paths.Fingerprint); err == nil {
		if value := strings.TrimSpace(string(input)); value != "" {
			return value, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read %s: %w", paths.Fingerprint, err)
	}
	if err := EnsureGlobalDir(paths); err != nil {
		return "", err
	}
	buffer := make([]byte, 32)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("generate fingerprint: %w", err)
	}
	value := hex.EncodeToString(buffer)
	if err := os.WriteFile(paths.Fingerprint, []byte(value+"\n"), globalFileMode); err != nil {
		return "", fmt.Errorf("write %s: %w", paths.Fingerprint, err)
	}
	return value, nil
}

// DefaultServiceURL resolves the service base URL: the explicit --service flag
// wins, then HISTORIC_SERVICE_URL, then the stored credential.
func DefaultServiceURL(explicit string, credentials *Credentials) string {
	if value := strings.TrimSpace(explicit); value != "" {
		return strings.TrimRight(value, "/")
	}
	if value := strings.TrimSpace(os.Getenv("HISTORIC_SERVICE_URL")); value != "" {
		return strings.TrimRight(value, "/")
	}
	if credentials != nil {
		return strings.TrimRight(strings.TrimSpace(credentials.ServiceURL), "/")
	}
	return ""
}

// InstallationName builds the `device_name` shown on the SPA approval page.
func InstallationName() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "unknown-host"
	}
	return fmt.Sprintf("historic-cli (%s, %s)", host, runtime.GOOS)
}

// HashContent returns the hex SHA-256 of one file's bytes, the value the
// snapshot stores and the ingest payload echoes for unchanged files.
func HashContent(input []byte) string {
	sum := sha256.Sum256(input)
	return hex.EncodeToString(sum[:])
}
