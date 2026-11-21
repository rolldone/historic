package syncer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"historic/internal/config"
	"historic/internal/domain"
	"historic/internal/markdown"
)

// Background on the delta model (KEPUTUSAN #2): the payload is a diff between
// the current Markdown state and the last snapshot the service accepted. There
// is no pending queue — a failed sync leaves the snapshot untouched, so the next
// write re-sends the union of everything that has not reached the service yet.

var topicFolderPattern = regexp.MustCompile(`^([0-9]{5}|[0-9]{13})-(.+)$`)

// Binding is the per-project link stored in .historic/.sync/binding.json.
type Binding struct {
	WorkspaceRemoteID uint64    `json:"workspace_remote_id"`
	BindingID         string    `json:"binding_id"`
	BoundAt           time.Time `json:"bound_at"`
	WorkspaceName     string    `json:"workspace_name,omitempty"`
	// ServiceURL is recorded for `whoami`/`doctor` diagnostics; the credential
	// file stays the authority for requests.
	ServiceURL string `json:"service_url,omitempty"`
}

// SyncDir returns <workspace.Histories>/.sync.
func SyncDir(workspace config.Workspace) string {
	return filepath.Join(workspace.Histories, SyncDirName)
}

// BindingPath returns the binding file path.
func BindingPath(workspace config.Workspace) string {
	return filepath.Join(SyncDir(workspace), BindingFileName)
}

// SnapshotPath returns the snapshot file path.
func SnapshotPath(workspace config.Workspace) string {
	return filepath.Join(SyncDir(workspace), SnapshotFileName)
}

// LoadBinding reads the per-project binding. os.ErrNotExist means "not
// connected" and is the normal state for a workspace that never ran connect.
func LoadBinding(workspace config.Workspace) (Binding, error) {
	input, err := os.ReadFile(BindingPath(workspace))
	if err != nil {
		return Binding{}, err
	}
	var binding Binding
	if err := json.Unmarshal(input, &binding); err != nil {
		return Binding{}, fmt.Errorf("parse %s: %w", BindingPath(workspace), err)
	}
	return binding, nil
}

// SaveBinding writes the binding atomically under .historic/.sync/.
func SaveBinding(workspace config.Workspace, binding Binding) error {
	return writeJSON(BindingPath(workspace), binding)
}

// RemoveBinding deletes binding.json, tolerating a missing file.
func RemoveBinding(workspace config.Workspace) error {
	if err := os.Remove(BindingPath(workspace)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", BindingPath(workspace), err)
	}
	return nil
}

// FileState is one managed Markdown file as recorded in the snapshot.
type FileState struct {
	TopicID string `json:"topic_id"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
}

// TopicState is one topic as recorded in the snapshot. It keeps the fields the
// payload repeats for unchanged topics so a metadata-only change is still a
// detectable delta.
type TopicState struct {
	ID     string            `json:"id"`
	Slug   string            `json:"slug,omitempty"`
	Title  string            `json:"title,omitempty"`
	Status string            `json:"status,omitempty"`
	Files  map[string]string `json:"files"`
	// Deleted marks a topic the payload announced as removed. It is kept until
	// the next successful sync so the diff does not resurrect it.
	Deleted bool `json:"deleted,omitempty"`
}

// Snapshot is the last state the service accepted.
type Snapshot struct {
	WorkspaceRemoteID uint64                `json:"workspace_remote_id,omitempty"`
	BindingID         string                `json:"binding_id,omitempty"`
	UpdatedAt         string                `json:"updated_at,omitempty"`
	Topics            map[string]TopicState `json:"topics"`
}

// LoadSnapshot reads snapshot.json; a missing file is an empty snapshot.
func LoadSnapshot(workspace config.Workspace) (Snapshot, error) {
	input, err := os.ReadFile(SnapshotPath(workspace))
	if errors.Is(err, os.ErrNotExist) {
		return Snapshot{Topics: map[string]TopicState{}}, nil
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("read %s: %w", SnapshotPath(workspace), err)
	}
	var snapshot Snapshot
	if err := json.Unmarshal(input, &snapshot); err != nil {
		return Snapshot{}, fmt.Errorf("parse %s: %w", SnapshotPath(workspace), err)
	}
	if snapshot.Topics == nil {
		snapshot.Topics = map[string]TopicState{}
	}
	return snapshot, nil
}

// SaveSnapshot replaces snapshot.json atomically. It is only called after the
// service answered 200 with accepted/duplicate.
func SaveSnapshot(workspace config.Workspace, snapshot Snapshot) error {
	return writeJSON(SnapshotPath(workspace), snapshot)
}

// Scan builds the current state of the workspace from Markdown. A topic that
// exists in both storage regions is read from the open workdir only, matching
// lifecycle.TopicLocation's "open is authoritative" rule, because one topic id
// may appear only once per payload.
func Scan(workspace config.Workspace) (map[string]TopicState, error) {
	state := make(map[string]TopicState)
	for _, root := range []string{workspace.Histories, workspace.Database} {
		entries, err := os.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", root, err)
		}
		for _, entry := range entries {
			match := topicFolderPattern.FindStringSubmatch(entry.Name())
			if len(match) != 3 {
				continue
			}
			if !entry.IsDir() {
				continue
			}
			id := match[1]
			if _, exists := state[id]; exists {
				// The open workdir was scanned first and wins.
				continue
			}
			topic, err := scanTopic(filepath.Join(root, entry.Name()), id)
			if err != nil {
				return nil, err
			}
			state[id] = topic
		}
	}
	return state, nil
}

func scanTopic(path, id string) (TopicState, error) {
	slug := ""
	if match := topicFolderPattern.FindStringSubmatch(filepath.Base(path)); len(match) == 3 {
		slug = match[2]
	}
	topic := TopicState{ID: id, Slug: slug, Files: map[string]string{}}
	metadata, err := markdown.ReadTopicMetadata(path)
	switch {
	case err == nil:
		topic.Title = metadata.Title
		if metadata.ID.String() != "" {
			topic.ID = metadata.ID.String()
		}
	case errors.Is(err, os.ErrNotExist):
		// A topic without _meta.yaml still contributes its Markdown files; the
		// service can rebuild metadata from content.
	default:
		return TopicState{}, fmt.Errorf("read topic metadata %s: %w", path, err)
	}

	statuses := make([]domain.Status, 0)
	err = filepath.WalkDir(path, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			// The sync payload never follows a symlink: the managed workspace
			// has none, and a planted one must not leak bytes outside the topic.
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		base := filepath.Base(current)
		if base == markdown.MetaFilename || !strings.EqualFold(filepath.Ext(current), ".md") {
			return nil
		}
		relative, relErr := filepath.Rel(path, current)
		if relErr != nil {
			return relErr
		}
		relative = filepath.ToSlash(relative)
		input, readErr := os.ReadFile(current)
		if readErr != nil {
			return fmt.Errorf("read %s: %w", current, readErr)
		}
		document, parseErr := markdown.Parse(current, input)
		if parseErr != nil {
			if markdown.LooksLikeHistoricFile(input) {
				return fmt.Errorf("parse %s: %w", current, parseErr)
			}
			// Plain Markdown assets are not managed files; they are not part of
			// the managed-file payload.
			return nil
		}
		statuses = append(statuses, document.Frontmatter.Status)
		topic.Files[relative] = HashContent(input)
		return nil
	})
	if err != nil {
		return TopicState{}, fmt.Errorf("scan topic %s: %w", path, err)
	}
	topic.Status = domain.AggregateStatus(statuses).String()
	if topic.Title == "" {
		topic.Title = strings.ReplaceAll(slug, "-", " ")
	}
	return topic, nil
}

// FileDelta is one entry of `topics[].files[]` in the payload.
type FileDelta struct {
	Path    string `json:"path"`
	Content string `json:"content,omitempty"`
	SHA256  string `json:"sha256,omitempty"`
	Status  string `json:"status"`
	Deleted bool   `json:"deleted,omitempty"`
}

// TopicDelta is one entry of `topics[]` in the payload.
type TopicDelta struct {
	ID        string      `json:"id"`
	Slug      string      `json:"slug,omitempty"`
	Title     string      `json:"title,omitempty"`
	Status    string      `json:"status,omitempty"`
	UpdatedAt string      `json:"updated_at,omitempty"`
	Deleted   bool        `json:"deleted,omitempty"`
	Files     []FileDelta `json:"files"`
}

// Delta is the computed difference between the workspace and the snapshot.
type Delta struct {
	Topics []TopicDelta
	// ContentChanged reports whether any topic metadata or file bytes differ.
	ContentChanged bool
}

// FileStatus values accepted by the v1 contract.
const (
	StatusAdded     = "added"
	StatusModified  = "modified"
	StatusDeleted   = "deleted"
	StatusUnchanged = "unchanged"
)

// ComputeDelta diffs the current state against the previous snapshot. Files
// whose hash is unchanged are reported as `unchanged` with only their sha256, so
// the payload stays small while still letting the service detect drift.
func ComputeDelta(workspace config.Workspace, current map[string]TopicState, previous Snapshot) (Delta, error) {
	delta := Delta{Topics: make([]TopicDelta, 0)}
	ids := make([]string, 0, len(current)+len(previous.Topics))
	for id := range current {
		ids = append(ids, id)
	}
	for id := range previous.Topics {
		if _, ok := current[id]; !ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	seen := make(map[string]bool, len(ids))

	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		now, exists := current[id]
		before, known := previous.Topics[id]

		if !exists {
			if !known || before.Deleted {
				continue
			}
			delta.Topics = append(delta.Topics, hiddenTopicDelta(id, before))
			delta.ContentChanged = true
			continue
		}

		files, changed, err := fileDeltas(workspace, now, before)
		if err != nil {
			return Delta{}, err
		}
		metadataChanged := !known || before.Deleted ||
			before.Title != now.Title || before.Status != now.Status || before.Slug != now.Slug
		if !changed && !metadataChanged {
			continue
		}
		delta.Topics = append(delta.Topics, TopicDelta{
			ID: now.ID, Slug: now.Slug, Title: now.Title, Status: now.Status, Files: files,
		})
		delta.ContentChanged = true
	}
	return delta, nil
}

// hiddenTopicDelta is the payload entry for a topic removed since the snapshot.
// Its files are announced as deleted so the service knows which paths to drop.
func hiddenTopicDelta(id string, before TopicState) TopicDelta {
	paths := make([]string, 0, len(before.Files))
	for path := range before.Files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	files := make([]FileDelta, 0, len(paths))
	for _, path := range paths {
		files = append(files, FileDelta{Path: path, Status: StatusDeleted, Deleted: true})
	}
	return TopicDelta{
		ID: id, Slug: before.Slug, Title: before.Title, Status: before.Status,
		Deleted: true, Files: files,
	}
}

// fileDeltas compares one topic's files against the snapshot. `changed` reports
// whether at least one file was added, modified or deleted.
func fileDeltas(workspace config.Workspace, now, before TopicState) ([]FileDelta, bool, error) {
	paths := make([]string, 0, len(now.Files)+len(before.Files))
	for path := range now.Files {
		paths = append(paths, path)
	}
	for path := range before.Files {
		if _, ok := now.Files[path]; !ok {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	files := make([]FileDelta, 0, len(paths))
	changed := false
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		if seen[path] {
			continue
		}
		seen[path] = true
		newHash, exists := now.Files[path]
		oldHash, known := before.Files[path]
		switch {
		case exists && known && newHash == oldHash:
			files = append(files, FileDelta{Path: path, SHA256: newHash, Status: StatusUnchanged})
		case exists:
			content, err := readTopicFile(workspace, now, path)
			if err != nil {
				return nil, false, err
			}
			status := StatusModified
			if !known {
				status = StatusAdded
			}
			files = append(files, FileDelta{Path: path, Content: content, Status: status})
			changed = true
		default:
			files = append(files, FileDelta{Path: path, Status: StatusDeleted, Deleted: true})
			changed = true
		}
	}
	return files, changed, nil
}

// readTopicFile returns a managed file's bytes as a string for the payload.
func readTopicFile(workspace config.Workspace, topic TopicState, relative string) (string, error) {
	dir, err := topicDir(workspace, topic.ID)
	if err != nil {
		return "", err
	}
	input, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(relative)))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", relative, err)
	}
	return string(input), nil
}

// topicDir resolves a topic folder under the open workdir first, then the
// closed mirror.
func topicDir(workspace config.Workspace, id string) (string, error) {
	for _, root := range []string{workspace.Histories, workspace.Database} {
		entries, err := os.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			match := topicFolderPattern.FindStringSubmatch(entry.Name())
			if len(match) != 3 || match[1] != id {
				continue
			}
			return filepath.Join(root, entry.Name()), nil
		}
	}
	return "", fmt.Errorf("%w: %s", domain.ErrTopicMissing, id)
}

// SnapshotFrom builds the next snapshot from the current state, so a successful
// sync records exactly what it sent.
func SnapshotFrom(binding Binding, current map[string]TopicState) Snapshot {
	next := Snapshot{
		WorkspaceRemoteID: binding.WorkspaceRemoteID,
		BindingID:         binding.BindingID,
		UpdatedAt:         time.Now().UTC().Format(time.RFC3339),
		Topics:            make(map[string]TopicState, len(current)),
	}
	for id, topic := range current {
		files := make(map[string]string, len(topic.Files))
		for path, hash := range topic.Files {
			files[path] = hash
		}
		next.Topics[id] = TopicState{
			ID: topic.ID, Slug: topic.Slug, Title: topic.Title, Status: topic.Status, Files: files,
		}
	}
	return next
}

// bodyFingerprint hashes the parts of a payload that identify the delta, so a
// retried request can reuse its op_id when the content is identical. The op_type
// label is deliberately excluded: a failed `save` retried through `historic sync`
// carries the same delta under a different label and must still reuse the op_id
// the service may already have accepted (WO 01b: no duplicate row on retry).
func bodyFingerprint(topics []TopicDelta, workspaceRemoteID uint64) string {
	clone := make([]TopicDelta, len(topics))
	copy(clone, topics)
	canonical, _ := json.Marshal(struct {
		WorkspaceID uint64       `json:"workspace_remote_id"`
		Topics      []TopicDelta `json:"topics"`
	}{WorkspaceID: workspaceRemoteID, Topics: clone})
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}
