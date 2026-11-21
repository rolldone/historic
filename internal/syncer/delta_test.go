package syncer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"historic/internal/config"
	"historic/internal/domain"
	"historic/internal/markdown"
)

// setupWorkspace creates a real initialized workspace so Scan exercises the same
// layout the CLI writes.
func setupWorkspace(t *testing.T) config.Workspace {
	t.Helper()
	workspace, err := config.Initialize(t.TempDir())
	if err != nil {
		t.Fatalf("initialize workspace: %v", err)
	}
	return workspace
}

// writeTopic creates <topic>/<relative> with valid Historic frontmatter.
func writeTopic(t *testing.T, workspace config.Workspace, id, slug, relative, title string, status domain.Status, body string) string {
	t.Helper()
	topic := filepath.Join(workspace.Histories, id+"-"+slug)
	path := filepath.Join(topic, filepath.FromSlash(relative))
	document, err := markdown.NewDocument(domain.Frontmatter{
		ID: domain.ID(id), Title: title, Status: status, Created: "2026-11-22",
	}, body)
	if err != nil {
		t.Fatalf("build document: %v", err)
	}
	if err := markdown.WriteFile(path, document); err != nil {
		t.Fatalf("write document: %v", err)
	}
	return path
}

func deltaTopic(t *testing.T, workspace config.Workspace, previous Snapshot, id string) (TopicDelta, bool) {
	t.Helper()
	current, err := Scan(workspace)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	delta, err := ComputeDelta(workspace, current, previous)
	if err != nil {
		t.Fatalf("compute delta: %v", err)
	}
	for _, topic := range delta.Topics {
		if topic.ID == id {
			return topic, true
		}
	}
	return TopicDelta{}, false
}

func fileDelta(t *testing.T, topic TopicDelta, path string) FileDelta {
	t.Helper()
	for _, file := range topic.Files {
		if file.Path == path {
			return file
		}
	}
	t.Fatalf("file %q missing from topic %#v", path, topic)
	return FileDelta{}
}

func TestComputeDeltaAgainstEmptySnapshotMarksEveryFileAdded(t *testing.T) {
	workspace := setupWorkspace(t)
	writeTopic(t, workspace, "00001", "alpha", "note.md", "Alpha", domain.StatusProgress, "hello\n")

	topic, ok := deltaTopic(t, workspace, Snapshot{}, "00001")
	if !ok {
		t.Fatal("first sync omitted the topic")
	}
	if topic.Title != "alpha" || topic.Status != "progress" {
		t.Fatalf("topic metadata = %#v", topic)
	}
	file := fileDelta(t, topic, "note.md")
	if file.Status != StatusAdded || !strings.Contains(file.Content, "hello\n") || file.Deleted {
		t.Fatalf("file delta = %#v", file)
	}
	if file.SHA256 != "" {
		t.Fatalf("added file must carry content, not sha256: %#v", file)
	}
}

func TestComputeDeltaIsEmptyWhenNothingChanged(t *testing.T) {
	workspace := setupWorkspace(t)
	writeTopic(t, workspace, "00001", "alpha", "note.md", "Alpha", domain.StatusProgress, "hello\n")
	current, err := Scan(workspace)
	if err != nil {
		t.Fatal(err)
	}
	delta, err := ComputeDelta(workspace, current, SnapshotFrom(Binding{WorkspaceRemoteID: 7}, current))
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.Topics) != 0 || delta.ContentChanged {
		t.Fatalf("unchanged workspace produced a delta: %#v", delta)
	}
}

func TestComputeDeltaUsesShaForUnchangedFilesAndContentForModified(t *testing.T) {
	workspace := setupWorkspace(t)
	notePath := writeTopic(t, workspace, "00001", "alpha", "note.md", "Alpha", domain.StatusProgress, "v1\n")
	writeTopic(t, workspace, "00001", "alpha", "other.md", "Other", domain.StatusProgress, "stable\n")
	current, err := Scan(workspace)
	if err != nil {
		t.Fatal(err)
	}
	previous := SnapshotFrom(Binding{WorkspaceRemoteID: 7}, current)

	document, err := markdown.NewDocument(domain.Frontmatter{
		ID: "00001", Title: "Alpha", Status: domain.StatusProgress, Created: "2026-11-22",
	}, "v2\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := markdown.WriteFile(notePath, document); err != nil {
		t.Fatal(err)
	}

	topic, ok := deltaTopic(t, workspace, previous, "00001")
	if !ok {
		t.Fatal("modified file did not produce a delta")
	}
	modified := fileDelta(t, topic, "note.md")
	if modified.Status != StatusModified || !strings.Contains(modified.Content, "v2\n") {
		t.Fatalf("modified file = %#v", modified)
	}
	unchanged := fileDelta(t, topic, "other.md")
	if unchanged.Status != StatusUnchanged || unchanged.Content != "" || unchanged.SHA256 != HashContent([]byte(unchangedContent(t, workspace, "other.md"))) {
		t.Fatalf("unchanged file = %#v", unchanged)
	}
}

func unchangedContent(t *testing.T, workspace config.Workspace, relative string) string {
	t.Helper()
	input, err := os.ReadFile(filepath.Join(workspace.Histories, "00001-alpha", relative))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return string(input)
}

func TestComputeDeltaReportsDeletedFile(t *testing.T) {
	workspace := setupWorkspace(t)
	writeTopic(t, workspace, "00001", "alpha", "note.md", "Alpha", domain.StatusProgress, "hello\n")
	gone := writeTopic(t, workspace, "00001", "alpha", "gone.md", "Gone", domain.StatusProgress, "bye\n")
	current, err := Scan(workspace)
	if err != nil {
		t.Fatal(err)
	}
	previous := SnapshotFrom(Binding{WorkspaceRemoteID: 7}, current)

	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	topic, ok := deltaTopic(t, workspace, previous, "00001")
	if !ok {
		t.Fatal("deleted file did not produce a delta")
	}
	deleted := fileDelta(t, topic, "gone.md")
	if deleted.Status != StatusDeleted || !deleted.Deleted || deleted.Content != "" {
		t.Fatalf("deleted file = %#v", deleted)
	}
}

func TestComputeDeltaReportsDeletedTopicWithItsFiles(t *testing.T) {
	workspace := setupWorkspace(t)
	topicDir := filepath.Join(workspace.Histories, "00001-alpha")
	writeTopic(t, workspace, "00001", "alpha", "note.md", "Alpha", domain.StatusProgress, "hello\n")
	current, err := Scan(workspace)
	if err != nil {
		t.Fatal(err)
	}
	previous := SnapshotFrom(Binding{WorkspaceRemoteID: 7}, current)

	if err := os.RemoveAll(topicDir); err != nil {
		t.Fatal(err)
	}
	topic, ok := deltaTopic(t, workspace, previous, "00001")
	if !ok {
		t.Fatal("deleted topic did not produce a delta")
	}
	if !topic.Deleted {
		t.Fatalf("topic deleted flag missing: %#v", topic)
	}
	file := fileDelta(t, topic, "note.md")
	if file.Status != StatusDeleted || !file.Deleted {
		t.Fatalf("deleted topic file = %#v", file)
	}
}

func TestComputeDeltaRespectsMetadataOnlyChange(t *testing.T) {
	workspace := setupWorkspace(t)
	writeTopic(t, workspace, "00001", "alpha", "note.md", "Alpha", domain.StatusProgress, "hello\n")
	// The topic manifest carries the title; editing it alone must still produce
	// a delta even though no Markdown file changed.
	topicDir := filepath.Join(workspace.Histories, "00001-alpha")
	metadata := markdown.TopicMetadata{ID: "00001", Title: "Alpha", Created: "2026-11-22"}
	if err := markdown.WriteTopicMetadata(filepath.Join(topicDir, markdown.MetaFilename), metadata); err != nil {
		t.Fatalf("write topic metadata: %v", err)
	}
	current, err := Scan(workspace)
	if err != nil {
		t.Fatal(err)
	}
	previous := SnapshotFrom(Binding{WorkspaceRemoteID: 7}, current)

	metadata.Title = "Alpha Renamed"
	if err := markdown.WriteTopicMetadata(filepath.Join(topicDir, markdown.MetaFilename), metadata); err != nil {
		t.Fatal(err)
	}

	topic, ok := deltaTopic(t, workspace, previous, "00001")
	if !ok {
		t.Fatal("metadata-only change did not produce a delta")
	}
	if topic.Title != "Alpha Renamed" {
		t.Fatalf("topic title = %q", topic.Title)
	}
	if file := fileDelta(t, topic, "note.md"); file.Status != StatusUnchanged {
		t.Fatalf("file delta = %#v", file)
	}
}

func TestOpenTopicWinsOverClosedMirror(t *testing.T) {
	workspace := setupWorkspace(t)
	writeTopic(t, workspace, "00001", "alpha", "note.md", "Alpha", domain.StatusProgress, "open\n")
	closed := filepath.Join(workspace.Database, "00001-alpha")
	if err := os.MkdirAll(closed, 0o755); err != nil {
		t.Fatal(err)
	}
	document, err := markdown.NewDocument(domain.Frontmatter{
		ID: "00001", Title: "Alpha", Status: domain.StatusProgress, Created: "2026-11-22",
	}, "closed\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := markdown.WriteFile(filepath.Join(closed, "note.md"), document); err != nil {
		t.Fatal(err)
	}

	current, err := Scan(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if got := current["00001"].Files["note.md"]; got != HashContent([]byte(unchangedContent(t, workspace, "note.md"))) {
		t.Fatalf("closed copy leaked into the scan: %q", got)
	}
}

func TestFingerprintIsStableAndRandom(t *testing.T) {
	dir := filepath.Join(t.TempDir(), GlobalDirName)
	paths := GlobalPaths{
		Dir:         dir,
		AuthFile:    filepath.Join(dir, AuthFileName),
		Fingerprint: filepath.Join(dir, FingerprintFileName),
	}
	first, err := Fingerprint(paths)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	if len(first) != 64 {
		t.Fatalf("fingerprint length = %d, want 64 hex chars", len(first))
	}
	second, err := Fingerprint(paths)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("fingerprint changed between calls: %q vs %q", first, second)
	}
	info, err := os.Stat(paths.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("fingerprint mode = %o, want 600", mode)
	}
	if info, err := os.Stat(paths.Dir); err != nil {
		t.Fatal(err)
	} else if mode := info.Mode().Perm(); mode != 0o700 {
		t.Fatalf("credential dir mode = %o, want 700", mode)
	}
}
