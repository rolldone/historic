package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ErrLoginRequired reports that stored credentials can no longer be refreshed.
// The caller removes them and asks the user to run `historic login` again.
var ErrLoginRequired = errors.New("sesi kedaluwarsa; jalankan `historic login` lagi")

// ErrNotConnected reports that the workspace has no binding yet.
var ErrNotConnected = errors.New("workspace belum terhubung; jalankan `historic connect`")

// APIError is a non-2xx response with the service's message.
type APIError struct {
	Status  int
	Message string
	// Code is the RFC 8628-style `error` field when the service sends one.
	Code string
}

func (err *APIError) Error() string {
	if err.Message != "" {
		return err.Message
	}
	return fmt.Sprintf("service menjawab HTTP %d", err.Status)
}

// Client talks to the Historic service. It is deliberately thin: every method
// maps to one endpoint of the v1 contract.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	// Now is injectable so tests can force an expired access token.
	Now func() time.Time
}

// NewClient builds a client for a base URL such as http://100.125.175.34:8090.
func NewClient(baseURL string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTP:    &http.Client{Timeout: 30 * time.Second},
		Now:     time.Now,
	}
}

// DeviceStart is the `POST /api/auth/device/start` response.
type DeviceStart struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURL string `json:"verification_url"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

// DevicePoll is the `POST /api/auth/device/token` response. Pending, denied and
// expired all arrive with Status + Error and no tokens.
type DevicePoll struct {
	Status       string    `json:"status"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	TokenType    string    `json:"token_type"`
	ExpiresIn    int       `json:"expires_in"`
	Member       *Member   `json:"member"`
	Error        string    `json:"error"`
	ErrorDesc    string    `json:"error_description"`
	ReceivedAt   time.Time `json:"-"`
}

// TokenSet is the shape shared by device/token, login and refresh.
type TokenSet struct {
	AccessToken  string  `json:"access_token"`
	RefreshToken string  `json:"refresh_token"`
	TokenType    string  `json:"token_type"`
	ExpiresIn    int     `json:"expires_in"`
	Member       *Member `json:"member"`
}

// BindResult is the `POST /api/workspaces/bind` response.
type BindResult struct {
	WorkspaceRemoteID uint64    `json:"workspace_remote_id"`
	BindingID         string    `json:"binding_id"`
	BoundAt           time.Time `json:"bound_at"`
	CreatedNew        bool      `json:"created_new"`
	Workspace         struct {
		ID   uint64 `json:"id"`
		Name string `json:"name"`
	} `json:"workspace"`
}

// BoundWorkspace is one row of `GET /api/workspaces/bound`.
type BoundWorkspace struct {
	WorkspaceRemoteID uint64    `json:"workspace_remote_id"`
	Name              string    `json:"name"`
	BindingID         string    `json:"binding_id"`
	BoundAt           time.Time `json:"bound_at"`
}

// IngestResponse is the `POST /api/ingest/ops` response.
type IngestResponse struct {
	OpID          string `json:"op_id"`
	Accepted      bool   `json:"accepted"`
	Duplicate     bool   `json:"duplicate"`
	TopicsCount   int    `json:"topics_count"`
	FilesCount    int    `json:"files_count"`
	ReceivedAt    string `json:"received_at"`
	PayloadVerion int    `json:"payload_version"`
}

// DeviceStart begins a device flow. `verification_url` is returned as-is: the
// contract pins it to the service's AppURL, so the CLI never rewrites it.
func (client *Client) DeviceStart(ctx context.Context, deviceName string) (DeviceStart, error) {
	var out DeviceStart
	err := client.do(ctx, http.MethodPost, "/api/auth/device/start", "", map[string]string{"device_name": deviceName}, &out)
	return out, err
}

// DevicePoll exchanges a device_code. A pending result is not an error: the
// caller keeps polling until the code is authorized, denied or expired.
func (client *Client) DevicePoll(ctx context.Context, deviceCode string) (DevicePoll, error) {
	body := map[string]string{
		"device_code": deviceCode,
		"grant_type":  "urn:ietf:params:oauth:grant-type:device_code",
	}
	var out DevicePoll
	err := client.do(ctx, http.MethodPost, "/api/auth/device/token", "", body, &out)
	out.ReceivedAt = client.now()
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case "authorization_pending", "access_denied", "expired_token":
			// Terminal/pending states travel as 400 with a code; surface them
			// as a normal poll result so the caller can branch on Status.
			// `slow_down` is deliberately not swallowed: it is a 429 that
			// carries the backoff instruction, and the caller must grow the
			// poll interval.
			return out, nil
		}
	}
	return out, err
}

// Me returns the authenticated member.
func (client *Client) Me(ctx context.Context, accessToken string) (Member, error) {
	var out struct {
		Member Member `json:"member"`
	}
	err := client.do(ctx, http.MethodGet, "/api/auth/me", accessToken, nil, &out)
	return out.Member, err
}

// Refresh rotates the refresh token.
func (client *Client) Refresh(ctx context.Context, refreshToken string) (TokenSet, error) {
	var out TokenSet
	err := client.do(ctx, http.MethodPost, "/api/auth/refresh", "", map[string]string{"refresh_token": refreshToken}, &out)
	return out, err
}

// Logout revokes a refresh token. The service answers 200 even for an unknown
// token, which keeps `historic logout` idempotent.
func (client *Client) Logout(ctx context.Context, refreshToken string) error {
	return client.do(ctx, http.MethodPost, "/api/auth/logout", "", map[string]string{"refresh_token": refreshToken}, nil)
}

// Bind links this workspace to a remote workspace. A nil workspaceRemoteID lets
// the service pick a same-named unbound workspace or create one.
func (client *Client) Bind(ctx context.Context, accessToken string, workspaceRemoteID *uint64, name, fingerprint string) (BindResult, error) {
	body := map[string]any{"fingerprint": fingerprint}
	if name != "" {
		body["name"] = name
	}
	if workspaceRemoteID != nil {
		body["workspace_remote_id"] = *workspaceRemoteID
	}
	var out BindResult
	err := client.do(ctx, http.MethodPost, "/api/workspaces/bind", accessToken, body, &out)
	return out, err
}

// Unbind releases the binding. The binding_id guards against another CLI
// releasing a binding it does not own (the service answers 404 there).
func (client *Client) Unbind(ctx context.Context, accessToken string, workspaceRemoteID uint64, bindingID string) error {
	body := map[string]any{"workspace_remote_id": workspaceRemoteID}
	if bindingID != "" {
		body["binding_id"] = bindingID
	}
	return client.do(ctx, http.MethodPost, "/api/workspaces/unbind", accessToken, body, nil)
}

// BoundWorkspaces lists the member's bound workspaces.
func (client *Client) BoundWorkspaces(ctx context.Context, accessToken string) ([]BoundWorkspace, error) {
	var out struct {
		Workspaces []BoundWorkspace `json:"workspaces"`
	}
	err := client.do(ctx, http.MethodGet, "/api/workspaces/bound", accessToken, nil, &out)
	return out.Workspaces, err
}

// Ingest posts one sync operation.
func (client *Client) Ingest(ctx context.Context, accessToken string, payload []byte) (IngestResponse, error) {
	var out IngestResponse
	err := client.doRaw(ctx, http.MethodPost, "/api/ingest/ops", accessToken, payload, &out)
	return out, err
}

func (client *Client) now() time.Time {
	if client.Now != nil {
		return client.Now()
	}
	return time.Now()
}

func (client *Client) do(ctx context.Context, method, path, accessToken string, body any, out any) error {
	var payload []byte
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		payload = encoded
	}
	return client.doRaw(ctx, method, path, accessToken, payload, out)
}

func (client *Client) doRaw(ctx context.Context, method, path, accessToken string, payload []byte, out any) error {
	if client.BaseURL == "" {
		return errors.New("base URL service belum diset; gunakan --service atau HISTORIC_SERVICE_URL")
	}
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	request, err := http.NewRequestWithContext(ctx, method, client.BaseURL+path, reader)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if accessToken != "" {
		request.Header.Set("Authorization", "Bearer "+accessToken)
	}
	response, err := client.HTTP.Do(request)
	if err != nil {
		return fmt.Errorf("hubungi %s: %w", client.BaseURL, err)
	}
	defer response.Body.Close()
	input, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("baca respons: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// RFC 8628-lite sends pending/denied/expired as 400 with a body that
		// still carries `status`; decode it so the caller can branch on the
		// state, while the error keeps the HTTP failure.
		if out != nil && len(bytes.TrimSpace(input)) > 0 {
			_ = json.Unmarshal(input, out)
		}
		return apiError(response.StatusCode, input)
	}
	if out == nil || len(bytes.TrimSpace(input)) == 0 {
		return nil
	}
	if err := json.Unmarshal(input, out); err != nil {
		return fmt.Errorf("parse respons: %w", err)
	}
	return nil
}

func apiError(status int, input []byte) error {
	var envelope struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
		Message          string `json:"message"`
	}
	_ = json.Unmarshal(input, &envelope)
	message := strings.TrimSpace(envelope.Message)
	if message == "" {
		message = strings.TrimSpace(envelope.ErrorDescription)
	}
	if message == "" {
		message = strings.TrimSpace(envelope.Error)
	}
	if message == "" {
		message = strings.TrimSpace(string(input))
	}
	if message == "" {
		message = http.StatusText(status)
	}
	return &APIError{Status: status, Message: message, Code: envelope.Error}
}
