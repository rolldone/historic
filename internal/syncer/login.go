package syncer

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// LoginOptions carries the interactivity hooks for `historic login`. Keeping
// them in the syncer lets the command stay a thin wrapper and makes the flow
// testable against a mock server.
type LoginOptions struct {
	ServiceURL string
	// DeviceName is the label shown on the SPA approval page.
	DeviceName string
	// Notify receives the user_code and verification_url once, before polling.
	Notify func(start DeviceStart)
	// Status receives occasional human progress lines ("menunggu persetujuan").
	Status func(message string)
	// OpenBrowser tries to open the verification URL. A failure is not fatal:
	// the URL is already printed by Notify.
	OpenBrowser func(url string) error
	// PollInterval overrides the server-provided interval (tests use a
	// millisecond interval).
	PollInterval time.Duration
	// Timeout caps the whole flow; the server's expires_in wins when smaller.
	Timeout time.Duration
	// Now/Sleep are injectable for deterministic tests.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
}

// Login runs the device flow and stores the resulting credentials.
//
// Poll policy follows RFC 8628-lite from the v1 contract: wait `interval`
// seconds between polls, grow the interval on `slow_down`, stop on
// authorized/denied/expired.
func Login(ctx context.Context, paths GlobalPaths, options LoginOptions) (Credentials, error) {
	serviceURL := DefaultServiceURL(options.ServiceURL, nil)
	if serviceURL == "" {
		return Credentials{}, errors.New("base URL service wajib: gunakan --service atau set HISTORIC_SERVICE_URL")
	}
	client := NewClient(serviceURL)
	if options.Now != nil {
		client.Now = options.Now
	}
	sleep := options.Sleep
	if sleep == nil {
		sleep = sleepContext
	}
	deviceName := strings.TrimSpace(options.DeviceName)
	if deviceName == "" {
		deviceName = InstallationName()
	}

	start, err := client.DeviceStart(ctx, deviceName)
	if err != nil {
		return Credentials{}, fmt.Errorf("mulai device flow: %w", err)
	}
	if options.Notify != nil {
		options.Notify(start)
	}
	if strings.TrimSpace(start.VerificationURL) != "" && options.OpenBrowser != nil {
		// Best effort: a headless box just keeps the printed URL.
		_ = options.OpenBrowser(start.VerificationURL)
	}

	interval := time.Duration(start.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if options.PollInterval > 0 {
		interval = options.PollInterval
	}
	deadline := client.now().Add(time.Duration(start.ExpiresIn) * time.Second)
	if start.ExpiresIn <= 0 {
		deadline = client.now().Add(15 * time.Minute)
	}
	if options.Timeout > 0 {
		if capped := client.now().Add(options.Timeout); capped.Before(deadline) {
			deadline = capped
		}
	}

	polls := 0
	for {
		if client.now().After(deadline) {
			return Credentials{}, errors.New("kode perangkat kedaluwarsa sebelum disetujui; jalankan `historic login` lagi")
		}
		if err := sleep(ctx, interval); err != nil {
			return Credentials{}, err
		}
		polls++
		poll, pollErr := client.DevicePoll(ctx, start.DeviceCode)
		var apiErr *APIError
		if errors.As(pollErr, &apiErr) {
			if apiErr.Status == http.StatusTooManyRequests {
				// slow_down: back off and keep polling inside the deadline.
				interval += 5 * time.Second
				if options.Status != nil {
					options.Status("terlalu sering polling; memperlambat…")
				}
				continue
			}
			return Credentials{}, fmt.Errorf("poll device token: %w", pollErr)
		}
		if pollErr != nil {
			return Credentials{}, fmt.Errorf("poll device token: %w", pollErr)
		}
		switch poll.Status {
		case "authorized":
			if poll.AccessToken == "" {
				return Credentials{}, errors.New("service menyatakan authorized tanpa access_token")
			}
			credentials := Credentials{
				ServiceURL:   serviceURL,
				AccessToken:  poll.AccessToken,
				RefreshToken: poll.RefreshToken,
				ExpiresAt:    client.now().Add(time.Duration(poll.ExpiresIn) * time.Second),
				CreatedAt:    client.now().UTC(),
			}
			if poll.Member != nil {
				credentials.Member = *poll.Member
			}
			if err := SaveCredentials(paths, credentials); err != nil {
				return Credentials{}, err
			}
			return credentials, nil
		case "denied":
			return Credentials{}, errors.New("permintaan login ditolak di halaman perangkat")
		case "expired":
			return Credentials{}, errors.New("kode perangkat kedaluwarsa; jalankan `historic login` lagi")
		case "pending":
			if options.Status != nil && polls%6 == 0 {
				options.Status(fmt.Sprintf("menunggu persetujuan di %s…", strings.TrimSpace(start.VerificationURL)))
			}
			continue
		default:
			// Unknown status with a code (for example authorization_pending)
			// keeps the flow alive rather than failing a legitimate approval.
			if poll.Error == "" {
				return Credentials{}, fmt.Errorf("status device flow tidak dikenal: %q", poll.Status)
			}
			continue
		}
	}
}

// Logout revokes the refresh token and removes the credential file. It is
// idempotent: no stored credentials is a successful no-op.
func Logout(ctx context.Context, paths GlobalPaths) (bool, error) {
	credentials, err := LoadCredentials(paths)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	revoked := false
	if token := strings.TrimSpace(credentials.RefreshToken); token != "" {
		client := NewClient(DefaultServiceURL("", &credentials))
		if err := client.Logout(ctx, token); err != nil {
			// A network failure must not trap the user in a logged-in state.
			// The local token is removed regardless; report the revoke failure
			// so the operator can revoke it server-side if needed.
			if removeErr := RemoveCredentials(paths); removeErr != nil {
				return false, errors.Join(err, removeErr)
			}
			return false, fmt.Errorf("hapus kredensial lokal sudah dilakukan, tetapi revoke ke server gagal: %w", err)
		}
		revoked = true
	}
	if err := RemoveCredentials(paths); err != nil {
		return revoked, err
	}
	return revoked, nil
}

func sleepContext(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
