package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"historic/internal/config"
	"historic/internal/domain"
	"historic/internal/markdown"
)

// authServer is a scripted stand-in for the service's auth endpoints.
type authServer struct {
	mu       sync.Mutex
	server   *httptest.Server
	requests []string

	startResponse   func() (int, any)
	pollResponses   []func(int) (int, any)
	pollCalls       int
	refreshResponse func(body map[string]string) (int, any)
	refreshCalls    int
	meResponse      func(token string) (int, any)
	logoutCalls     int
	logoutToken     string
}

func newAuthServer(t *testing.T) *authServer {
	t.Helper()
	instance := &authServer{}
	instance.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		instance.mu.Lock()
		defer instance.mu.Unlock()
		instance.requests = append(instance.requests, request.URL.Path)
		status, body := instance.route(request)
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		if body != nil {
			_ = json.NewEncoder(writer).Encode(body)
		}
	}))
	t.Cleanup(instance.server.Close)
	return instance
}

func (instance *authServer) route(request *http.Request) (int, any) {
	switch request.URL.Path {
	case "/api/auth/device/start":
		if instance.startResponse != nil {
			return instance.startResponse()
		}
		return http.StatusOK, map[string]any{
			"device_code": "dev-code", "user_code": "ABCD-1234",
			"verification_url": "https://example.test/device",
			"expires_in":       900, "interval": 5,
		}
	case "/api/auth/device/token":
		if len(instance.pollResponses) == 0 {
			return http.StatusInternalServerError, map[string]any{"error": "no scripted poll"}
		}
		index := instance.pollCalls
		if index >= len(instance.pollResponses) {
			index = len(instance.pollResponses) - 1
		}
		instance.pollCalls++
		return instance.pollResponses[index](instance.pollCalls)
	case "/api/auth/refresh":
		if instance.refreshResponse == nil {
			return http.StatusOK, map[string]any{
				"access_token": "fresh-access", "refresh_token": "fresh-refresh",
				"token_type": "Bearer", "expires_in": 3600,
			}
		}
		instance.refreshCalls++
		var body map[string]string
		_ = json.NewDecoder(request.Body).Decode(&body)
		return instance.refreshResponse(body)
	case "/api/auth/me":
		token := bearer(request)
		if instance.meResponse == nil {
			return http.StatusOK, map[string]any{"member": map[string]any{"id": 42, "email": "dev@example.test"}}
		}
		return instance.meResponse(token)
	case "/api/auth/logout":
		var body map[string]string
		_ = json.NewDecoder(request.Body).Decode(&body)
		instance.logoutCalls++
		instance.logoutToken = body["refresh_token"]
		return http.StatusOK, map[string]any{"ok": true}
	}
	return http.StatusNotFound, map[string]any{"error": "not found"}
}

func bearer(request *http.Request) string {
	value := request.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(value) > len(prefix) && value[:len(prefix)] == prefix {
		return value[len(prefix):]
	}
	return ""
}

func credentialPaths(t *testing.T) GlobalPaths {
	t.Helper()
	dir := filepath.Join(t.TempDir(), GlobalDirName)
	return GlobalPaths{Dir: dir, AuthFile: filepath.Join(dir, AuthFileName), Fingerprint: filepath.Join(dir, FingerprintFileName)}
}

func TestDeviceFlowPendingThenAuthorized(t *testing.T) {
	server := newAuthServer(t)
	server.pollResponses = []func(int) (int, any){
		func(int) (int, any) {
			return http.StatusBadRequest, map[string]any{"status": "pending", "error": "authorization_pending"}
		},
		func(int) (int, any) {
			return http.StatusOK, map[string]any{
				"status": "authorized", "access_token": "access-1", "refresh_token": "refresh-1",
				"token_type": "Bearer", "expires_in": 3600,
				"member": map[string]any{"id": 42, "email": "dev@example.test"},
			}
		},
	}
	paths := credentialPaths(t)
	var intervals []time.Duration
	var notices []string
	credentials, err := Login(context.Background(), paths, LoginOptions{
		ServiceURL: server.server.URL,
		Notify:     func(start DeviceStart) { notices = append(notices, start.UserCode) },
		Sleep: func(_ context.Context, d time.Duration) error {
			intervals = append(intervals, d)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if credentials.AccessToken != "access-1" || credentials.RefreshToken != "refresh-1" || credentials.Member.ID != 42 {
		t.Fatalf("credentials = %#v", credentials)
	}
	if len(notices) != 1 || notices[0] != "ABCD-1234" {
		t.Fatalf("user code notice = %#v", notices)
	}
	// The server interval is honoured for every poll before authorization.
	if len(intervals) != 2 || intervals[0] != 5*time.Second || intervals[1] != 5*time.Second {
		t.Fatalf("poll intervals = %#v", intervals)
	}
	stored, err := LoadCredentials(paths)
	if err != nil {
		t.Fatalf("stored credentials: %v", err)
	}
	if stored.ServiceURL != server.server.URL {
		t.Fatalf("stored service url = %q", stored.ServiceURL)
	}
}

func TestDeviceFlowSlowDownBacksOff(t *testing.T) {
	server := newAuthServer(t)
	server.pollResponses = []func(int) (int, any){
		func(int) (int, any) {
			return http.StatusTooManyRequests, map[string]any{"status": "pending", "error": "slow_down"}
		},
		func(int) (int, any) {
			return http.StatusOK, map[string]any{
				"status": "authorized", "access_token": "access-2", "refresh_token": "refresh-2", "expires_in": 3600,
			}
		},
	}
	var intervals []time.Duration
	_, err := Login(context.Background(), credentialPaths(t), LoginOptions{
		ServiceURL: server.server.URL,
		Sleep: func(_ context.Context, d time.Duration) error {
			intervals = append(intervals, d)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if len(intervals) != 2 {
		t.Fatalf("polls = %d, want 2", len(intervals))
	}
	if intervals[1] != intervals[0]+5*time.Second {
		t.Fatalf("slow_down did not grow the interval: %#v", intervals)
	}
}

func TestDeviceFlowDeniedStoresNothing(t *testing.T) {
	server := newAuthServer(t)
	server.pollResponses = []func(int) (int, any){
		func(int) (int, any) {
			return http.StatusBadRequest, map[string]any{"status": "denied", "error": "access_denied"}
		},
	}
	paths := credentialPaths(t)
	_, err := Login(context.Background(), paths, LoginOptions{
		ServiceURL: server.server.URL,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	})
	if err == nil {
		t.Fatal("denied device flow must fail")
	}
	if _, statErr := os.Stat(paths.AuthFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("auth.json written after a denial: %v", statErr)
	}
}

func TestDeviceFlowExpiredCodeFails(t *testing.T) {
	server := newAuthServer(t)
	server.pollResponses = []func(int) (int, any){
		func(int) (int, any) {
			return http.StatusBadRequest, map[string]any{"status": "expired", "error": "expired_token"}
		},
	}
	_, err := Login(context.Background(), credentialPaths(t), LoginOptions{
		ServiceURL: server.server.URL,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	})
	if err == nil {
		t.Fatal("expired device code must fail")
	}
}

func TestLoginStoresCredentialsWithPrivatePermissions(t *testing.T) {
	server := newAuthServer(t)
	server.pollResponses = []func(int) (int, any){
		func(int) (int, any) {
			return http.StatusOK, map[string]any{
				"status": "authorized", "access_token": "access-3", "refresh_token": "refresh-3", "expires_in": 3600,
			}
		},
	}
	paths := credentialPaths(t)
	if _, err := Login(context.Background(), paths, LoginOptions{
		ServiceURL: server.server.URL,
		Sleep:      func(context.Context, time.Duration) error { return nil },
	}); err != nil {
		t.Fatalf("login: %v", err)
	}
	dirInfo, err := os.Stat(paths.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if mode := dirInfo.Mode().Perm(); mode != 0o700 {
		t.Fatalf("credential dir mode = %o, want 700", mode)
	}
	fileInfo, err := os.Stat(paths.AuthFile)
	if err != nil {
		t.Fatal(err)
	}
	if mode := fileInfo.Mode().Perm(); mode != 0o600 {
		t.Fatalf("auth.json mode = %o, want 600", mode)
	}
	// A second login must not loosen the mode of an existing directory.
	if err := os.Chmod(paths.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SaveCredentials(paths, Credentials{AccessToken: "access-4"}); err != nil {
		t.Fatal(err)
	}
	if dirInfo, err = os.Stat(paths.Dir); err != nil {
		t.Fatal(err)
	} else if mode := dirInfo.Mode().Perm(); mode != 0o700 {
		t.Fatalf("credential dir mode after rewrite = %o, want 700", mode)
	}
}

func TestSessionRefreshesExpiredTokenBeforeRequest(t *testing.T) {
	server := newAuthServer(t)
	var seenTokens []string
	server.meResponse = func(token string) (int, any) {
		seenTokens = append(seenTokens, token)
		return http.StatusOK, map[string]any{"member": map[string]any{"id": 42, "email": "dev@example.test"}}
	}
	paths := credentialPaths(t)
	if err := SaveCredentials(paths, Credentials{
		ServiceURL: server.server.URL, AccessToken: "stale", RefreshToken: "refresh-old",
		ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	session, err := OpenSession(paths)
	if err != nil {
		t.Fatal(err)
	}
	var member Member
	if err := session.Do(context.Background(), func(ctx context.Context, token string) error {
		fetched, callErr := session.Client().Me(ctx, token)
		member = fetched
		return callErr
	}); err != nil {
		t.Fatalf("session call: %v", err)
	}
	if member.ID != 42 {
		t.Fatalf("member = %#v", member)
	}
	if len(seenTokens) != 1 || seenTokens[0] != "fresh-access" {
		t.Fatalf("request tokens = %#v, want the refreshed token", seenTokens)
	}
	stored, err := LoadCredentials(paths)
	if err != nil {
		t.Fatal(err)
	}
	if stored.AccessToken != "fresh-access" || stored.RefreshToken != "fresh-refresh" {
		t.Fatalf("rotated credentials not stored: %#v", stored)
	}
	if !stored.ExpiresAt.After(time.Now()) {
		t.Fatalf("refreshed expiry not in the future: %v", stored.ExpiresAt)
	}
}

func TestSessionRetriesOnceAfter401(t *testing.T) {
	server := newAuthServer(t)
	var seenTokens []string
	server.meResponse = func(token string) (int, any) {
		seenTokens = append(seenTokens, token)
		if token == "stale" {
			return http.StatusUnauthorized, map[string]any{"error": "token expired"}
		}
		return http.StatusOK, map[string]any{"member": map[string]any{"id": 42}}
	}
	paths := credentialPaths(t)
	if err := SaveCredentials(paths, Credentials{
		ServiceURL: server.server.URL, AccessToken: "stale", RefreshToken: "refresh-old",
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	session, err := OpenSession(paths)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Do(context.Background(), func(ctx context.Context, token string) error {
		_, callErr := session.Client().Me(ctx, token)
		return callErr
	}); err != nil {
		t.Fatalf("session call: %v", err)
	}
	if len(seenTokens) != 2 || seenTokens[0] != "stale" || seenTokens[1] != "fresh-access" {
		t.Fatalf("request tokens = %#v", seenTokens)
	}
	if server.refreshCalls != 0 {
		// The default refresh handler does not count; only a custom one does.
		t.Logf("refresh handler calls = %d", server.refreshCalls)
	}
}

func TestSessionDeletesCredentialsWhenRefreshFails(t *testing.T) {
	server := newAuthServer(t)
	server.refreshResponse = func(map[string]string) (int, any) {
		return http.StatusUnauthorized, map[string]any{"error": "invalid_grant"}
	}
	paths := credentialPaths(t)
	if err := SaveCredentials(paths, Credentials{
		ServiceURL: server.server.URL, AccessToken: "stale", RefreshToken: "revoked",
		ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	session, err := OpenSession(paths)
	if err != nil {
		t.Fatal(err)
	}
	err = session.Do(context.Background(), func(ctx context.Context, token string) error {
		_, callErr := session.Client().Me(ctx, token)
		return callErr
	})
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("err = %v, want ErrLoginRequired", err)
	}
	if _, statErr := os.Stat(paths.AuthFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("dead credentials kept on disk: %v", statErr)
	}
}

func TestLogoutRevokesAndRemovesCredentials(t *testing.T) {
	server := newAuthServer(t)
	paths := credentialPaths(t)
	if err := SaveCredentials(paths, Credentials{
		ServiceURL: server.server.URL, AccessToken: "access", RefreshToken: "refresh-9",
	}); err != nil {
		t.Fatal(err)
	}
	revoked, err := Logout(context.Background(), paths)
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	if !revoked || server.logoutCalls != 1 || server.logoutToken != "refresh-9" {
		t.Fatalf("revoked=%v calls=%d token=%q", revoked, server.logoutCalls, server.logoutToken)
	}
	if _, statErr := os.Stat(paths.AuthFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("auth.json kept after logout: %v", statErr)
	}
	// Idempotent: a second logout is a successful no-op.
	if revoked, err := Logout(context.Background(), paths); err != nil || revoked {
		t.Fatalf("second logout = %v, %v", revoked, err)
	}
}

// ingestRecorder captures every /api/ingest/ops payload.
type ingestRecorder struct {
	mu       sync.Mutex
	payloads []Payload
	status   int
	body     any
	calls    int
}

func newIngestServer(t *testing.T, recorder *ingestRecorder) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		recorder.mu.Lock()
		defer recorder.mu.Unlock()
		if request.URL.Path != "/api/ingest/ops" {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		var payload Payload
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		recorder.calls++
		recorder.payloads = append(recorder.payloads, payload)
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		if recorder.body != nil {
			_ = json.NewEncoder(writer).Encode(recorder.body)
			return
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"op_id": payload.OpID, "accepted": status == http.StatusOK, "duplicate": false,
			"topics_count": len(payload.Topics), "payload_version": PayloadVersion,
		})
	}))
	t.Cleanup(server.Close)
	return server
}

// syncFixture is a workspace ready to sync: credentials, binding and one topic.
type syncFixture struct {
	workspace config.Workspace
	paths     GlobalPaths
	recorder  *ingestRecorder
	server    *httptest.Server
}

func newSyncFixture(t *testing.T) syncFixture {
	t.Helper()
	workspace, err := config.Initialize(t.TempDir())
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	recorder := &ingestRecorder{}
	server := newIngestServer(t, recorder)
	paths := credentialPaths(t)
	if err := SaveCredentials(paths, Credentials{
		ServiceURL: server.URL, AccessToken: "access", RefreshToken: "refresh",
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := SaveBinding(workspace, Binding{WorkspaceRemoteID: 11, BindingID: "wb_000000000001"}); err != nil {
		t.Fatal(err)
	}
	return syncFixture{workspace: workspace, paths: paths, recorder: recorder, server: server}
}

func (fixture syncFixture) writeTopic(t *testing.T, id, body string) {
	t.Helper()
	document, err := markdown.NewDocument(domain.Frontmatter{
		ID: domain.ID(id), Title: "Topic " + id, Status: domain.StatusProgress, Created: "2026-11-22",
	}, body)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(fixture.workspace.Histories, id+"-topic", "note.md")
	if err := markdown.WriteFile(path, document); err != nil {
		t.Fatal(err)
	}
}

func TestRunStaysSilentWithoutCredentialsOrBinding(t *testing.T) {
	workspace, err := config.Initialize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	paths := credentialPaths(t)
	result, syncErr := Run(context.Background(), workspace, paths, OpTypeSave)
	if result != nil || syncErr != nil {
		t.Fatalf("no credentials must be a silent skip, got %#v / %v", result, syncErr)
	}
	if err := SaveCredentials(paths, Credentials{AccessToken: "access", RefreshToken: "refresh"}); err != nil {
		t.Fatal(err)
	}
	result, syncErr = Run(context.Background(), workspace, paths, OpTypeSave)
	if result != nil || syncErr != nil {
		t.Fatalf("no binding must be a silent skip, got %#v / %v", result, syncErr)
	}
}

func TestRunSendsDeltaAndSavesSnapshot(t *testing.T) {
	fixture := newSyncFixture(t)
	fixture.writeTopic(t, "00001", "hello\n")

	result, err := Run(context.Background(), fixture.workspace, fixture.paths, OpTypeSave)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if result == nil || result.Topics != 1 || result.Files != 1 || result.OpType != OpTypeSave {
		t.Fatalf("result = %#v", result)
	}
	if len(fixture.recorder.payloads) != 1 {
		t.Fatalf("payloads = %d", len(fixture.recorder.payloads))
	}
	payload := fixture.recorder.payloads[0]
	if payload.PayloadVersion != PayloadVersion || payload.OpType != OpTypeSave || payload.WorkspaceRemoteID != 11 {
		t.Fatalf("payload header = %#v", payload)
	}
	if payload.Device.Fingerprint == "" || len(payload.Device.Fingerprint) != 64 {
		t.Fatalf("fingerprint missing from payload: %#v", payload.Device)
	}
	if payload.OpID != result.OpID {
		t.Fatalf("op id mismatch: %q vs %q", payload.OpID, result.OpID)
	}
	if len(payload.Topics) != 1 || payload.Topics[0].Files[0].Status != StatusAdded {
		t.Fatalf("topics = %#v", payload.Topics)
	}
	snapshot, err := LoadSnapshot(fixture.workspace)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.WorkspaceRemoteID != 11 || len(snapshot.Topics) != 1 || snapshot.Topics["00001"].Files["note.md"] == "" {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	// Nothing changed: the next hook is silent and sends nothing.
	result, err = Run(context.Background(), fixture.workspace, fixture.paths, OpTypeSave)
	if err != nil || result != nil {
		t.Fatalf("second run = %#v, %v", result, err)
	}
	if len(fixture.recorder.payloads) != 1 {
		t.Fatalf("unchanged workspace sent another payload")
	}
}

func TestRunKeepsSnapshotAfterFailureAndRetriesUnion(t *testing.T) {
	fixture := newSyncFixture(t)
	fixture.writeTopic(t, "00001", "first\n")
	fixture.recorder.status = http.StatusInternalServerError
	fixture.recorder.body = map[string]any{"error": "boom"}

	result, err := Run(context.Background(), fixture.workspace, fixture.paths, OpTypeSave)
	if err == nil {
		t.Fatal("500 response must surface as a sync error")
	}
	var syncErr *SyncError
	if !errors.As(err, &syncErr) {
		t.Fatalf("err = %T, want *SyncError", err)
	}
	if result == nil || !result.Pending || result.Topics != 1 {
		t.Fatalf("partial result = %#v", result)
	}
	if _, statErr := os.Stat(SnapshotPath(fixture.workspace)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("snapshot written after a failure: %v", statErr)
	}

	// A further write must send the union: the failed topic plus the new one.
	fixture.writeTopic(t, "00002", "second\n")
	fixture.recorder.status = http.StatusOK
	fixture.recorder.body = nil
	result, err = Run(context.Background(), fixture.workspace, fixture.paths, OpTypeSave)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if result == nil || result.Topics != 2 {
		t.Fatalf("retry result = %#v, want 2 topics", result)
	}
	last := fixture.recorder.payloads[len(fixture.recorder.payloads)-1]
	if len(last.Topics) != 2 {
		t.Fatalf("retry payload topics = %d, want 2", len(last.Topics))
	}
	snapshot, err := LoadSnapshot(fixture.workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Topics) != 2 {
		t.Fatalf("snapshot after retry = %#v", snapshot.Topics)
	}
}

func TestRunReusesOpIDForIdenticalRetry(t *testing.T) {
	fixture := newSyncFixture(t)
	fixture.writeTopic(t, "00001", "hello\n")
	fixture.recorder.status = http.StatusBadGateway
	fixture.recorder.body = map[string]any{"error": "gateway"}

	first, err := Run(context.Background(), fixture.workspace, fixture.paths, OpTypeSave)
	if err == nil || first == nil {
		t.Fatalf("first run = %#v, %v", first, err)
	}
	fixture.recorder.status = http.StatusOK
	fixture.recorder.body = nil
	// The retry goes through `historic sync`, which labels the op `rebuild`.
	// The op_id must still be reused: the service may already have accepted the
	// `save` row under that id, and the contract keys idempotency on op_id.
	second, err := Run(context.Background(), fixture.workspace, fixture.paths, OpTypeManual)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if second == nil || second.OpID != first.OpID {
		t.Fatalf("retry op id = %#v, want %q", second, first.OpID)
	}
	if second.OpType != OpTypeManual {
		t.Fatalf("retry op type = %q", second.OpType)
	}
	if _, statErr := os.Stat(filepath.Join(SyncDir(fixture.workspace), OpIDFileName)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("pending op kept after success: %v", statErr)
	}
}

func TestRunReportsUnboundWorkspaceOn403(t *testing.T) {
	fixture := newSyncFixture(t)
	fixture.writeTopic(t, "00001", "hello\n")
	fixture.recorder.status = http.StatusForbidden
	fixture.recorder.body = map[string]any{"message": "workspace tidak terikat"}

	_, err := Run(context.Background(), fixture.workspace, fixture.paths, OpTypeSave)
	if !errors.Is(err, ErrNotConnected) {
		t.Fatalf("err = %v, want ErrNotConnected", err)
	}
}

func TestManualSyncExplainsMissingLoginOrBinding(t *testing.T) {
	workspace, err := config.Initialize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	paths := credentialPaths(t)
	if _, err := ManualSync(context.Background(), workspace, paths); err == nil || !strings.Contains(err.Error(), "belum login") {
		t.Fatalf("missing login err = %v", err)
	}
	if err := SaveCredentials(paths, Credentials{AccessToken: "a", RefreshToken: "r"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ManualSync(context.Background(), workspace, paths); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("missing binding err = %v", err)
	}
	if err := SaveBinding(workspace, Binding{WorkspaceRemoteID: 1, BindingID: "wb_1"}); err != nil {
		t.Fatal(err)
	}
	// Connected but nothing to send: a nil result with no error.
	result, err := ManualSync(context.Background(), workspace, paths)
	if err != nil || result != nil {
		t.Fatalf("empty manual sync = %#v, %v", result, err)
	}
}

func ExampleNewClient() {
	client := NewClient("http://127.0.0.1:8090/")
	fmt.Println(client.BaseURL)
	// Output: http://127.0.0.1:8090
}
