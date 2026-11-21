package syncer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// refreshSkew renews an access token slightly before the service would reject
// it, so a normal command does not pay for a failed request.
const refreshSkew = 30 * time.Second

// Session owns the credential set for one command run and refreshes it at most
// once per request, per KEPUTUSAN deliverable 3.
type Session struct {
	client *Client
	paths  GlobalPaths
	creds  Credentials
	// refreshed guards against looping when the service rejects even a fresh
	// token; the second failure ends the session.
	refreshed bool
}

// OpenSession loads stored credentials and builds a client. It reports
// os.ErrNotExist when the user never ran `historic login`.
func OpenSession(paths GlobalPaths) (*Session, error) {
	creds, err := LoadCredentials(paths)
	if err != nil {
		return nil, err
	}
	baseURL := DefaultServiceURL("", &creds)
	client := NewClient(baseURL)
	return &Session{client: client, paths: paths, creds: creds}, nil
}

// OpenSessionWithService is OpenSession with an explicit --service override.
func OpenSessionWithService(paths GlobalPaths, serviceURL string) (*Session, error) {
	creds, err := LoadCredentials(paths)
	if err != nil {
		return nil, err
	}
	client := NewClient(DefaultServiceURL(serviceURL, &creds))
	return &Session{client: client, paths: paths, creds: creds}, nil
}

// Client exposes the underlying client for endpoint calls.
func (session *Session) Client() *Client { return session.client }

// Credentials returns a copy of the current token set.
func (session *Session) Credentials() Credentials { return session.creds }

// Member returns the cached member identity.
func (session *Session) Member() Member { return session.creds.Member }

// AccessToken returns a currently valid access token, refreshing first when the
// stored one is expired or about to expire.
func (session *Session) AccessToken(ctx context.Context) (string, error) {
	if session.creds.AccessToken != "" && !session.expired() {
		return session.creds.AccessToken, nil
	}
	return session.refresh(ctx)
}

// Do runs an authenticated request with the access token. A 401 triggers exactly
// one refresh + retry; if that also fails the credentials are removed and
// ErrLoginRequired is returned.
func (session *Session) Do(ctx context.Context, run func(ctx context.Context, accessToken string) error) error {
	token, err := session.AccessToken(ctx)
	if err != nil {
		return err
	}
	err = run(ctx, token)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
		return err
	}
	token, refreshErr := session.refresh(ctx)
	if refreshErr != nil {
		return refreshErr
	}
	return run(ctx, token)
}

func (session *Session) expired() bool {
	if session.creds.ExpiresAt.IsZero() {
		// A token without a recorded expiry is assumed fresh; a 401 path exists
		// for exactly that case.
		return false
	}
	return session.client.now().Add(refreshSkew).After(session.creds.ExpiresAt)
}

func (session *Session) refresh(ctx context.Context) (string, error) {
	if session.refreshed {
		return "", session.failLoginRequired()
	}
	session.refreshed = true
	if session.creds.RefreshToken == "" {
		return "", session.failLoginRequired()
	}
	tokens, err := session.client.Refresh(ctx, session.creds.RefreshToken)
	if err != nil {
		return "", session.failLoginRequired()
	}
	session.creds.AccessToken = tokens.AccessToken
	session.creds.RefreshToken = tokens.RefreshToken
	session.creds.ExpiresAt = session.client.now().Add(time.Duration(tokens.ExpiresIn) * time.Second)
	if tokens.Member != nil {
		session.creds.Member = *tokens.Member
	}
	if err := SaveCredentials(session.paths, session.creds); err != nil {
		return "", fmt.Errorf("simpan kredensial hasil refresh: %w", err)
	}
	return session.creds.AccessToken, nil
}

// failLoginRequired drops unusable credentials so the next run reports "not
// logged in" instead of replaying a dead refresh token.
func (session *Session) failLoginRequired() error {
	_ = RemoveCredentials(session.paths)
	return ErrLoginRequired
}

// Store replaces the session credentials and persists them.
func (session *Session) Store(creds Credentials) error {
	creds.ServiceURL = DefaultServiceURL(creds.ServiceURL, nil)
	if err := SaveCredentials(session.paths, creds); err != nil {
		return err
	}
	session.creds = creds
	session.client.BaseURL = creds.ServiceURL
	session.refreshed = false
	return nil
}
