package syncer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"historic/internal/config"
)

// PayloadVersion is the only payload version the v1 contract accepts.
const PayloadVersion = 1

// Operation types accepted by POST /api/ingest/ops.
const (
	OpTypeSave    = "save"
	OpTypeClose   = "close"
	OpTypeStatus  = "status"
	OpTypeDelete  = "delete"
	OpTypeRebuild = "rebuild"
)

// maxTopicsPerOp mirrors the service limit: a payload with more topics is
// rejected, so a large workspace is split into several operations.
const maxTopicsPerOp = 500

// Device carries the audit identity of the installation.
type Device struct {
	Fingerprint string `json:"fingerprint"`
	Name        string `json:"name"`
	CLIVersion  string `json:"cli_version"`
}

// Payload is the v1 request body.
type Payload struct {
	OpID              string       `json:"op_id"`
	PayloadVersion    int          `json:"payload_version"`
	OpType            string       `json:"op_type"`
	WorkspaceRemoteID uint64       `json:"workspace_remote_id"`
	Device            Device       `json:"device"`
	CreatedAt         string       `json:"created_at"`
	Topics            []TopicDelta `json:"topics"`
}

// pendingOp records the op_id of a payload whose response was never confirmed.
// Re-sending identical content reuses the id so the service answers `duplicate`
// instead of storing a second row (contract idempotency).
type pendingOp struct {
	Fingerprint string `json:"fingerprint"`
	OpID        string `json:"op_id"`
	OpType      string `json:"op_type"`
	CreatedAt   string `json:"created_at"`
}

// Result reports what the sync hook did. A nil Result means "silent skip".
type Result struct {
	OpID      string `json:"op_id,omitempty"`
	OpType    string `json:"op_type,omitempty"`
	Topics    int    `json:"topics"`
	Files     int    `json:"files"`
	Duplicate bool   `json:"duplicate,omitempty"`
	// Pending stays true when a batch succeeded but a later one failed; the
	// snapshot is then unchanged and the next write re-sends the remainder.
	Pending bool `json:"pending,omitempty"`
	// Batches counts the operations sent; >1 only for a workspace above the
	// per-operation topic limit.
	Batches int `json:"batches,omitempty"`
}

// SyncError is a non-fatal failure the caller turns into a warning. The write
// operation itself already succeeded.
type SyncError struct {
	Err error
}

func (err *SyncError) Error() string { return err.Err.Error() }
func (err *SyncError) Unwrap() error { return err.Err }

// Run computes the delta and posts it. It returns (nil, nil) when there is
// nothing to sync, and a *SyncError when the attempt failed.
//
// Preconditions are checked first: no credentials or no binding means the
// workspace is simply not connected, which is not an error and must stay silent
// (zero-regression for users who never ran login/connect).
func Run(ctx context.Context, workspace config.Workspace, paths GlobalPaths, opType string) (*Result, error) {
	credentials, err := LoadCredentials(paths)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, &SyncError{Err: err}
	}
	if strings.TrimSpace(credentials.RefreshToken) == "" && strings.TrimSpace(credentials.AccessToken) == "" {
		return nil, nil
	}
	binding, err := LoadBinding(workspace)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, &SyncError{Err: err}
	}
	if opType == "" {
		opType = OpTypeRebuild
	}
	return post(ctx, workspace, paths, credentials, binding, opType)
}

// post is Run after the preconditions resolved.
func post(ctx context.Context, workspace config.Workspace, paths GlobalPaths, credentials Credentials, binding Binding, opType string) (*Result, error) {
	session, err := OpenSessionWithService(paths, credentials.ServiceURL)
	if err != nil {
		return nil, &SyncError{Err: err}
	}
	current, err := Scan(workspace)
	if err != nil {
		return nil, &SyncError{Err: err}
	}
	previous, err := LoadSnapshot(workspace)
	if err != nil {
		return nil, &SyncError{Err: err}
	}
	// A binding swap (disconnect/reconnect) makes the old snapshot meaningless:
	// the remote workspace starts from scratch, so everything counts as new.
	if previous.WorkspaceRemoteID != 0 && previous.WorkspaceRemoteID != binding.WorkspaceRemoteID {
		previous = Snapshot{Topics: map[string]TopicState{}}
	}
	delta, err := ComputeDelta(workspace, current, previous)
	if err != nil {
		return nil, &SyncError{Err: err}
	}
	if len(delta.Topics) == 0 {
		return nil, nil
	}

	fingerprint, err := Fingerprint(paths)
	if err != nil {
		return nil, &SyncError{Err: err}
	}

	batches := chunkTopics(delta.Topics, maxTopicsPerOp)
	result := &Result{OpType: opType, Batches: len(batches)}
	pending := loadPending(workspace)
	sentFingerprints := make([]string, 0, len(batches))

	for _, batch := range batches {
		payload, fingerprintKey, err := buildPayload(batch, opType, binding.WorkspaceRemoteID, fingerprint, pending)
		if err != nil {
			return nil, &SyncError{Err: err}
		}
		response, err := sendIngest(ctx, session, payload)
		if err != nil {
			// Record the op_id for an identical retry, then stop: later batches
			// would be a partial delta without a snapshot update anyway.
			savePending(workspace, pendingOp{Fingerprint: fingerprintKey, OpID: payload.OpID, OpType: opType, CreatedAt: payload.CreatedAt})
			result.OpID = payload.OpID
			result.Pending = true
			result.Topics += countTopics(batch)
			result.Files += countFiles(batch)
			return result, &SyncError{Err: err}
		}
		sentFingerprints = append(sentFingerprints, fingerprintKey)
		result.OpID = response.OpID
		result.Duplicate = response.Duplicate
		result.Topics += len(batch)
		result.Files += countFiles(batch)
	}

	// Every batch reached the service: record the exact state that was sent.
	if err := SaveSnapshot(workspace, SnapshotFrom(binding, current)); err != nil {
		return result, &SyncError{Err: err}
	}
	pending = dropPending(pending, sentFingerprints)
	savePending(workspace, pending)
	return result, nil
}

func chunkTopics(topics []TopicDelta, size int) [][]TopicDelta {
	if size <= 0 {
		size = maxTopicsPerOp
	}
	batches := make([][]TopicDelta, 0, (len(topics)+size-1)/size)
	for start := 0; start < len(topics); start += size {
		end := start + size
		if end > len(topics) {
			end = len(topics)
		}
		batches = append(batches, topics[start:end])
	}
	return batches
}

// buildPayload assembles one request. It reuses the pending op_id when the
// payload is byte-identical to a previous unconfirmed attempt.
func buildPayload(batch []TopicDelta, opType string, workspaceRemoteID uint64, fingerprint string, pending pendingOp) (Payload, string, error) {
	fingerprintKey := bodyFingerprint(batch, workspaceRemoteID)
	payload := Payload{
		PayloadVersion:    PayloadVersion,
		OpType:            opType,
		WorkspaceRemoteID: workspaceRemoteID,
		Device: Device{
			Fingerprint: fingerprint,
			Name:        InstallationName(),
			CLIVersion:  config.VersionName,
		},
		Topics: batch,
	}
	if pending.Fingerprint == fingerprintKey && pending.OpID != "" {
		payload.OpID = pending.OpID
		payload.CreatedAt = pending.CreatedAt
	} else {
		opID, err := newOpID()
		if err != nil {
			return Payload{}, "", err
		}
		payload.OpID = opID
		payload.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	return payload, fingerprintKey, nil
}

// newOpID mints a contract-legal id: 6..128 chars of [A-Za-z0-9._:-].
func newOpID() (string, error) {
	buffer := make([]byte, 10)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("generate op_id: %w", err)
	}
	return fmt.Sprintf("%d-%s", time.Now().UTC().UnixMilli(), hex.EncodeToString(buffer)), nil
}

func sendIngest(ctx context.Context, session *Session, payload Payload) (IngestResponse, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return IngestResponse{}, fmt.Errorf("encode payload: %w", err)
	}
	var response IngestResponse
	err = session.Do(ctx, func(ctx context.Context, accessToken string) error {
		result, callErr := session.Client().Ingest(ctx, accessToken, body)
		if callErr != nil {
			return callErr
		}
		response = result
		return nil
	})
	if err != nil {
		return IngestResponse{}, describeIngestError(err)
	}
	if !response.Accepted && !response.Duplicate {
		return response, errors.New("service tidak menerima payload (accepted=false)")
	}
	return response, nil
}

func describeIngestError(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusForbidden:
			return fmt.Errorf("%w (%s)", ErrNotConnected, apiErr.Message)
		case http.StatusUnauthorized:
			return err
		case http.StatusRequestEntityTooLarge:
			return fmt.Errorf("payload melebihi batas 8 MiB: %s", apiErr.Message)
		}
	}
	return err
}

func countTopics(topics []TopicDelta) int { return len(topics) }

func countFiles(topics []TopicDelta) int {
	files := 0
	for _, topic := range topics {
		files += len(topic.Files)
	}
	return files
}

// pendingPath is .historic/.sync/pending-op.json.
func pendingPath(workspace config.Workspace) string {
	return filepath.Join(SyncDir(workspace), OpIDFileName)
}

// loadPending reads the last unconfirmed op_id. A missing or unreadable file is
// an empty entry: losing the id only costs a possible duplicate row, never a
// failed sync.
func loadPending(workspace config.Workspace) pendingOp {
	input, err := os.ReadFile(pendingPath(workspace))
	if err != nil {
		return pendingOp{}
	}
	var pending pendingOp
	if err := json.Unmarshal(input, &pending); err != nil {
		return pendingOp{}
	}
	return pending
}

func savePending(workspace config.Workspace, pending pendingOp) {
	if pending.OpID == "" {
		_ = os.Remove(pendingPath(workspace))
		return
	}
	_ = writeJSON(pendingPath(workspace), pending)
}

func dropPending(pending pendingOp, sent []string) pendingOp {
	sort.Strings(sent)
	for _, key := range sent {
		if pending.Fingerprint == key {
			return pendingOp{}
		}
	}
	return pending
}

// writeJSON writes an atomically replaced JSON file under the workspace,
// creating the parent directory (0700) when needed.
func writeJSON(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	input, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	input = append(input, '\n')
	temporary, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary %s: %w", path, err)
	}
	name := temporary.Name()
	defer func() { _ = os.Remove(name) }()
	if err := temporary.Chmod(0o600); err == nil {
		_, err = temporary.Write(input)
	}
	if err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}
