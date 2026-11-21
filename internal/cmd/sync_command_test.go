package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"historic/internal/syncer"
)

// serviceStub records the bind/unbind/ingest traffic a command causes.
type serviceStub struct {
	mu       sync.Mutex
	server   *httptest.Server
	ingests  []syncer.Payload
	binds    int
	unbinds  int
	failure  int
	boundID  string
	remoteID uint64
}

func newServiceStub(t *testing.T) *serviceStub {
	t.Helper()
	stub := &serviceStub{boundID: "wb_000000000042", remoteID: 42}
	stub.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/api/workspaces/bind":
			stub.binds++
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"workspace_remote_id": stub.remoteID, "binding_id": stub.boundID,
				"bound_at": "2026-11-22T10:00:00Z", "created_new": stub.binds == 1,
				"workspace": map[string]any{"id": stub.remoteID, "name": "demo"},
			})
		case "/api/workspaces/unbind":
			stub.unbinds++
			_, _ = writer.Write([]byte(`{"ok":true}`))
		case "/api/ingest/ops":
			var payload syncer.Payload
			_ = json.NewDecoder(request.Body).Decode(&payload)
			stub.ingests = append(stub.ingests, payload)
			if stub.failure != 0 {
				writer.WriteHeader(stub.failure)
				_, _ = writer.Write([]byte(`{"error":"simulated"}`))
				return
			}
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"op_id": payload.OpID, "accepted": true, "topics_count": len(payload.Topics),
			})
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (stub *serviceStub) ingestCount() int {
	stub.mu.Lock()
	defer stub.mu.Unlock()
	return len(stub.ingests)
}

// setupSyncedWorkspace prepares a workspace with one topic and, when connect is
// non-empty, a working binding against the stub.
func setupSyncedWorkspace(t *testing.T, stub *serviceStub) (root string, home string) {
	t.Helper()
	root = t.TempDir()
	t.Chdir(root)
	home = t.TempDir()
	t.Setenv("HISTORIC_HOME", home)
	if _, err := executeCommand(t, "init"); err != nil {
		t.Fatal(err)
	}
	if _, err := executeCommand(t, "create", "Alpha", "--id", "00001"); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(root, ".historic", "00001-alpha", "note.md")
	if err := os.WriteFile(note, []byte("---\ntitle: Note\nstatus: progress\ncreated: \"2026-11-22\"\n---\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if stub != nil {
		paths, err := syncer.DefaultGlobalPaths()
		if err != nil {
			t.Fatal(err)
		}
		if err := syncer.SaveCredentials(paths, syncer.Credentials{
			ServiceURL: stub.server.URL, AccessToken: "access", RefreshToken: "refresh",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := executeCommand(t, "connect"); err != nil {
			t.Fatalf("connect: %v", err)
		}
	}
	return root, home
}

func TestSaveWithoutLoginBehavesExactlyAsBefore(t *testing.T) {
	root, home := setupSyncedWorkspace(t, nil)
	if _, err := os.Stat(filepath.Join(home, ".historic")); !os.IsNotExist(err) {
		t.Fatalf("unexpected global credential dir created: %v", err)
	}
	output, err := executeCommand(t, "save", "00001", "--json")
	if err != nil {
		t.Fatalf("save: %v output=%s", err, output)
	}
	if strings.Contains(output, "synced") {
		t.Fatalf("hook spoke without login: %s", output)
	}
	var response map[string]any
	if err := json.Unmarshal([]byte(output), &response); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	data, _ := response["data"].(map[string]any)
	if _, exists := data["sync"]; exists {
		t.Fatalf("JSON envelope gained a sync field without login: %v", data)
	}
	if _, err := os.Stat(filepath.Join(root, ".historic", ".sync")); !os.IsNotExist(err) {
		t.Fatalf("sync artifacts written without login: %v", err)
	}
}

func TestSaveHookSendsDeltaWhenConnected(t *testing.T) {
	stub := newServiceStub(t)
	_, home := setupSyncedWorkspace(t, stub)

	output, err := executeCommand(t, "save", "00001", "--json")
	if err != nil {
		t.Fatalf("save: %v output=%s", err, output)
	}
	if count := stub.ingestCount(); count != 1 {
		t.Fatalf("ingest calls = %d, want 1 (output=%s)", count, output)
	}
	if !strings.Contains(output, `"ok":true`) || strings.Contains(output, "synced:") {
		t.Fatalf("JSON stdout must stay a single envelope: %s", output)
	}
	if _, err := os.Stat(filepath.Join(home, ".historic", "auth.json")); err != nil {
		t.Fatalf("auth.json missing: %v", err)
	}
	// A second identical save has nothing new: no extra payload.
	if _, err := executeCommand(t, "save", "00001"); err != nil {
		t.Fatal(err)
	}
	if count := stub.ingestCount(); count != 1 {
		t.Fatalf("unchanged delta sent twice: %d", count)
	}
}

func TestSaveHookPrintsHumanLine(t *testing.T) {
	stub := newServiceStub(t)
	setupSyncedWorkspace(t, stub)
	output, err := executeCommand(t, "save", "00001")
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if !strings.Contains(output, "synced: 1 topic, 1 file (op_id ") {
		t.Fatalf("human output missing sync summary:\n%s", output)
	}
}

func TestNoSyncFlagAndEnvBothSuppressRequests(t *testing.T) {
	stub := newServiceStub(t)
	setupSyncedWorkspace(t, stub)

	if _, err := executeCommand(t, "save", "00001", "--no-sync"); err != nil {
		t.Fatalf("save --no-sync: %v", err)
	}
	if count := stub.ingestCount(); count != 0 {
		t.Fatalf("--no-sync still sent %d payload(s)", count)
	}
	t.Setenv(histSyncDisabledEnv, "1")
	if _, err := executeCommand(t, "save", "00001"); err != nil {
		t.Fatalf("save with env: %v", err)
	}
	if count := stub.ingestCount(); count != 0 {
		t.Fatalf("HISTORIC_NO_SYNC=1 still sent %d payload(s)", count)
	}
	t.Setenv(histSyncDisabledEnv, "")
	if _, err := executeCommand(t, "save", "00001"); err != nil {
		t.Fatalf("save after opt-in: %v", err)
	}
	if count := stub.ingestCount(); count != 1 {
		t.Fatalf("sync did not resume: %d payload(s)", count)
	}
}

func TestCloseHookSendsCloseOp(t *testing.T) {
	stub := newServiceStub(t)
	setupSyncedWorkspace(t, stub)
	if _, err := executeCommand(t, "close", "00001"); err != nil {
		t.Fatalf("close: %v", err)
	}
	if count := stub.ingestCount(); count != 1 {
		t.Fatalf("close hook sent %d payload(s)", count)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if opType := stub.ingests[0].OpType; opType != syncer.OpTypeClose {
		t.Fatalf("op_type = %q, want close", opType)
	}
}

func TestSyncFailureWarnsButKeepsWriteSuccessful(t *testing.T) {
	stub := newServiceStub(t)
	stub.failure = http.StatusInternalServerError
	setupSyncedWorkspace(t, stub)

	output, err := executeCommand(t, "save", "00001")
	if err != nil {
		t.Fatalf("save must stay successful: %v output=%s", err, output)
	}
	if !strings.Contains(output, "sync warning (tidak fatal)") {
		t.Fatalf("failure warning missing:\n%s", output)
	}
	// The write itself is complete.
	if _, statErr := os.Stat(filepath.Join(".historic", ".database", "00001-alpha", "note.md")); statErr != nil {
		t.Fatalf("mirror missing after failed sync: %v", statErr)
	}
	// The snapshot must not claim the failed delta was accepted.
	snapshot := filepath.Join(".historic", ".sync", "snapshot.json")
	if input, statErr := os.ReadFile(snapshot); statErr == nil && strings.Contains(string(input), "00001") {
		t.Fatalf("snapshot recorded a failed sync: %s", input)
	}
}

func TestConnectIsIdempotentAndDisconnectRemovesBinding(t *testing.T) {
	stub := newServiceStub(t)
	setupSyncedWorkspace(t, stub)

	bindingPath := filepath.Join(".historic", ".sync", "binding.json")
	first, err := os.ReadFile(bindingPath)
	if err != nil {
		t.Fatalf("binding not written: %v", err)
	}
	if _, err := executeCommand(t, "connect"); err != nil {
		t.Fatalf("second connect: %v", err)
	}
	second, err := os.ReadFile(bindingPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatalf("reconnect changed the binding:\n%s\n%s", first, second)
	}
	if stub.binds != 2 {
		t.Fatalf("bind calls = %d, want 2", stub.binds)
	}

	if output, err := executeCommand(t, "disconnect"); err != nil {
		t.Fatalf("disconnect: %v output=%s", err, output)
	}
	if _, err := os.Stat(bindingPath); !os.IsNotExist(err) {
		t.Fatalf("binding kept after disconnect: %v", err)
	}
	if stub.unbinds != 1 {
		t.Fatalf("unbind calls = %d, want 1", stub.unbinds)
	}
	// Disconnected: the hook is silent again.
	if output, err := executeCommand(t, "save", "00001"); err != nil {
		t.Fatalf("save after disconnect: %v", err)
	} else if strings.Contains(output, "synced") {
		t.Fatalf("hook spoke after disconnect:\n%s", output)
	}
	if count := stub.ingestCount(); count != 0 {
		t.Fatalf("payload sent after disconnect: %d", count)
	}
}

func TestDoctorHidesSyncBlockWhenNeverConfigured(t *testing.T) {
	setupSyncedWorkspace(t, nil)
	output, err := executeCommand(t, "doctor", "--json")
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	var response struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(output), &response); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if _, exists := response.Data["sync"]; exists {
		t.Fatalf("doctor added a sync block without configuration: %v", response.Data)
	}
	human, err := executeCommand(t, "doctor")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(human, "Auth:") || strings.Contains(human, "Binding:") {
		t.Fatalf("doctor printed sync lines without configuration:\n%s", human)
	}
}

func TestDoctorReportsAuthAndBinding(t *testing.T) {
	stub := newServiceStub(t)
	setupSyncedWorkspace(t, stub)

	output, err := executeCommand(t, "doctor", "--json")
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	var response struct {
		Data struct {
			Sync *struct {
				LoggedIn  bool   `json:"logged_in"`
				Connected bool   `json:"connected"`
				BindingID string `json:"binding_id"`
			} `json:"sync"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(output), &response); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if response.Data.Sync == nil || !response.Data.Sync.LoggedIn || !response.Data.Sync.Connected {
		t.Fatalf("doctor sync block = %#v", response.Data.Sync)
	}
	if response.Data.Sync.BindingID != "wb_000000000042" {
		t.Fatalf("doctor binding id = %q", response.Data.Sync.BindingID)
	}
	human, err := executeCommand(t, "doctor")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(human, "Auth: logged in") || !strings.Contains(human, "Binding: workspace 42") {
		t.Fatalf("doctor human output missing auth/binding:\n%s", human)
	}
}

func TestWhoamiRequiresLogin(t *testing.T) {
	setupSyncedWorkspace(t, nil)
	output, err := executeCommand(t, "whoami", "--json")
	if err == nil {
		t.Fatalf("whoami must fail without login: %s", output)
	}
	if !strings.Contains(output, "belum login") {
		t.Fatalf("whoami JSON error unclear: %s", output)
	}
	if _, humanErr := executeCommand(t, "whoami"); humanErr == nil || !strings.Contains(humanErr.Error(), "belum login") {
		t.Fatalf("whoami human error = %v", humanErr)
	}
}

func TestStatusOnClosedTopicSendsStatusOp(t *testing.T) {
	stub := newServiceStub(t)
	setupSyncedWorkspace(t, stub)
	if _, err := executeCommand(t, "close", "00001"); err != nil {
		t.Fatalf("close: %v", err)
	}
	before := stub.ingestCount()

	closedNote := filepath.Join(".historic", ".database", "00001-alpha", "note.md")
	if _, err := executeCommand(t, "status", closedNote, "complete"); err != nil {
		t.Fatalf("status: %v", err)
	}
	if stub.ingestCount() != before+1 {
		t.Fatalf("status on a closed topic did not sync")
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if opType := stub.ingests[len(stub.ingests)-1].OpType; opType != syncer.OpTypeStatus {
		t.Fatalf("op_type = %q, want status", opType)
	}
}

func TestRebuildSendsRebuildOp(t *testing.T) {
	stub := newServiceStub(t)
	setupSyncedWorkspace(t, stub)
	if _, err := executeCommand(t, "rebuild"); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if stub.ingestCount() != 1 {
		t.Fatalf("rebuild hook sent %d payload(s)", stub.ingestCount())
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if opType := stub.ingests[0].OpType; opType != syncer.OpTypeRebuild {
		t.Fatalf("op_type = %q, want rebuild", opType)
	}
}

func TestManualSyncRetriesAfterHookFailure(t *testing.T) {
	stub := newServiceStub(t)
	stub.failure = http.StatusServiceUnavailable
	setupSyncedWorkspace(t, stub)

	if _, err := executeCommand(t, "save", "00001"); err != nil {
		t.Fatalf("save: %v", err)
	}
	if stub.ingestCount() != 1 {
		t.Fatalf("hook attempts = %d", stub.ingestCount())
	}
	stub.mu.Lock()
	stub.failure = 0
	stub.mu.Unlock()

	output, err := executeCommand(t, "sync")
	if err != nil {
		t.Fatalf("sync: %v output=%s", err, output)
	}
	if !strings.Contains(output, "synced: 1 topic, 1 file") {
		t.Fatalf("manual sync output = %s", output)
	}
	if stub.ingestCount() != 2 {
		t.Fatalf("manual sync calls = %d, want 2", stub.ingestCount())
	}
	// Fully synced now: a second manual sync has nothing to do.
	if output, err := executeCommand(t, "sync"); err != nil {
		t.Fatalf("second sync: %v", err)
	} else if !strings.Contains(output, "tidak ada perubahan") {
		t.Fatalf("second sync output = %s", output)
	}
}

func TestSyncDryRunDoesNotSend(t *testing.T) {
	stub := newServiceStub(t)
	setupSyncedWorkspace(t, stub)
	output, err := executeCommand(t, "sync", "--dry-run")
	if err != nil {
		t.Fatalf("sync --dry-run: %v", err)
	}
	if !strings.Contains(output, "00001") || !strings.Contains(output, "added") {
		t.Fatalf("dry run plan = %s", output)
	}
	if stub.ingestCount() != 0 {
		t.Fatalf("dry run sent a payload")
	}
}

func TestSyncWithoutLoginExplainsHowToFix(t *testing.T) {
	setupSyncedWorkspace(t, nil)
	if _, err := executeCommand(t, "sync"); err == nil || !strings.Contains(err.Error(), "belum login") {
		t.Fatalf("sync without login err = %v", err)
	}
}
