package token

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-gateway/internal/oauth"
	"codex-gateway/internal/store"
)

func TestNextRefreshAtSchedule(t *testing.T) {
	st := openStore(t)
	mgr := NewManager(st, oauth.NewClient("http://127.0.0.1"))
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		acc  store.OAuthAccount
		want time.Time
	}{
		{
			name: "long-lived token refreshes periodically",
			acc: store.OAuthAccount{
				UpdatedAt: base,
				ExpiresAt: base.Add(10 * 24 * time.Hour),
			},
			want: base.Add(AutoRefreshInterval),
		},
		{
			name: "one-hour token refreshes before expiry",
			acc: store.OAuthAccount{
				UpdatedAt: base,
				ExpiresAt: base.Add(time.Hour),
			},
			want: base.Add(time.Hour - AutoRefreshLead),
		},
		{
			name: "short token caps lead to one third of ttl",
			acc: store.OAuthAccount{
				UpdatedAt: base,
				ExpiresAt: base.Add(6 * time.Minute),
			},
			want: base.Add(4 * time.Minute),
		},
		{
			name: "expired token refreshes immediately",
			acc: store.OAuthAccount{
				UpdatedAt: base.Add(-time.Hour),
				ExpiresAt: base.Add(-time.Minute),
			},
			want: base,
		},
		{
			name: "missing updated_at uses refresh skew",
			acc: store.OAuthAccount{
				ExpiresAt: base.Add(time.Hour),
			},
			want: base.Add(time.Hour - RefreshSkew),
		},
		{
			name: "backward clock skew uses refresh skew",
			acc: store.OAuthAccount{
				UpdatedAt: base.Add(2 * time.Hour),
				ExpiresAt: base.Add(time.Hour),
			},
			want: base.Add(time.Hour - RefreshSkew),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mgr.nextRefreshAt(&tc.acc, base)
			if !got.Equal(tc.want) {
				t.Fatalf("nextRefreshAt = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAutoRefreshContinuouslyExtendsToken(t *testing.T) {
	var calls atomic.Int32
	var mu sync.Mutex
	var firstExp time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		n := calls.Add(1)
		wantRefresh := fmt.Sprintf("refresh-%d", n-1)
		if form.Get("refresh_token") != wantRefresh {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		exp := time.Now().Add(2 * time.Second).Unix()
		if n == 1 {
			mu.Lock()
			firstExp = time.Unix(exp, 0)
			mu.Unlock()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fmt.Sprintf("access-%d", n),
			"refresh_token": fmt.Sprintf("refresh-%d", n),
			"expires_in":    2,
		})
	}))
	defer srv.Close()

	st := openStore(t)
	var logs safeBuffer
	mgr := NewManager(st, oauth.NewClient(srv.URL))
	mgr.Log = slog.New(slog.NewTextHandler(&logs, nil))
	mgr.autoLead = 2 * time.Second
	mgr.autoInterval = time.Hour
	mgr.autoCheck = 25 * time.Millisecond
	mgr.autoRetryInitial = 25 * time.Millisecond

	if _, err := mgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "access-0",
		RefreshToken: "refresh-0",
		ExpiresAt:    time.Now().Add(-time.Second),
		AccountID:    "acc",
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.RunAutoRefresh(ctx)
	}()

	waitFor(t, 4*time.Second, func() bool {
		return calls.Load() >= 2
	})
	cancel()
	waitDone(t, done)

	acc, err := st.LoadOAuth(context.Background())
	if err != nil || acc == nil {
		t.Fatalf("load account = %+v %v", acc, err)
	}
	if acc.Status != store.OAuthActive {
		t.Fatalf("status = %s", acc.Status)
	}
	if acc.AccessToken == "access-0" || acc.AccessToken == "access-1" {
		t.Fatalf("access token did not advance: %s", acc.AccessToken)
	}
	if acc.RefreshToken == "refresh-0" || acc.RefreshToken == "refresh-1" {
		t.Fatalf("refresh token did not rotate: %s", acc.RefreshToken)
	}
	mu.Lock()
	initialExp := firstExp
	mu.Unlock()
	if !acc.ExpiresAt.After(initialExp) {
		t.Fatalf("expires_at = %v, want after %v", acc.ExpiresAt, initialExp)
	}
	logOut := logs.String()
	if !strings.Contains(logOut, "codex token refreshed automatically") {
		t.Fatalf("missing refresh log: %s", logOut)
	}
	for _, secret := range []string{"access-0", "access-1", "access-2", "refresh-0", "refresh-1", "refresh-2"} {
		if strings.Contains(logOut, secret) {
			t.Fatalf("logs leaked %s: %s", secret, logOut)
		}
	}
}

func TestAutoRefreshPeriodicExtensionAndNoSpuriousStartupRefresh(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-extended",
			"refresh_token": "refresh-extended",
			"expires_in":    864000,
		})
	}))
	defer srv.Close()

	st := openStore(t)
	mgr := NewManager(st, oauth.NewClient(srv.URL))
	mgr.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr.autoCheck = 15 * time.Millisecond
	mgr.autoRetryInitial = 15 * time.Millisecond

	var offset atomic.Int64
	mgr.clock = func() time.Time {
		return time.Now().Add(time.Duration(offset.Load()))
	}

	if _, err := mgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "access-initial",
		RefreshToken: "refresh-initial",
		ExpiresAt:    time.Now().Add(10 * 24 * time.Hour),
		AccountID:    "acc",
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.RunAutoRefresh(ctx)
	}()

	time.Sleep(70 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("fresh token refreshed on startup: calls = %d", calls.Load())
	}

	offset.Store(int64(AutoRefreshInterval + time.Minute))
	mgr.notify()

	waitFor(t, 2*time.Second, func() bool {
		return calls.Load() >= 1
	})
	cancel()
	waitDone(t, done)

	acc, err := st.LoadOAuth(context.Background())
	if err != nil || acc == nil {
		t.Fatalf("load account = %+v %v", acc, err)
	}
	if acc.AccessToken != "access-extended" || acc.RefreshToken != "refresh-extended" {
		t.Fatalf("account = %+v", acc)
	}
}

func TestAutoRefreshRetriesTemporaryErrorAndRecovers(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n < 3 {
			http.Error(w, "temporary failure", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-recovered",
			"refresh_token": "refresh-recovered",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	st := openStore(t)
	var logs safeBuffer
	mgr := NewManager(st, oauth.NewClient(srv.URL))
	mgr.Log = slog.New(slog.NewTextHandler(&logs, nil))
	mgr.autoCheck = 20 * time.Millisecond
	mgr.autoRetryInitial = 15 * time.Millisecond
	mgr.autoRetryMax = 60 * time.Millisecond

	if _, err := mgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "access-before-outage",
		RefreshToken: "refresh-before-outage",
		ExpiresAt:    time.Now().Add(-time.Minute),
		AccountID:    "acc",
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.RunAutoRefresh(ctx)
	}()

	waitFor(t, 2*time.Second, func() bool {
		acc, err := st.LoadOAuth(context.Background())
		return err == nil && acc != nil && acc.AccessToken == "access-recovered"
	})
	cancel()
	waitDone(t, done)

	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
	acc, err := st.LoadOAuth(context.Background())
	if err != nil || acc.Status != store.OAuthActive || acc.RefreshToken != "refresh-recovered" {
		t.Fatalf("account = %+v %v", acc, err)
	}
	logOut := logs.String()
	for _, secret := range []string{"access-before-outage", "refresh-before-outage", "access-recovered", "refresh-recovered"} {
		if strings.Contains(logOut, secret) {
			t.Fatalf("logs leaked %s: %s", secret, logOut)
		}
	}
}

func TestAutoRefreshStopsOnPermanentErrorAndResumesAfterLogin(t *testing.T) {
	var calls atomic.Int32
	var allow atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !allow.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-resumed",
			"refresh_token": "refresh-resumed",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	st := openStore(t)
	mgr := NewManager(st, oauth.NewClient(srv.URL))
	mgr.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr.autoCheck = 15 * time.Millisecond
	mgr.autoRetryInitial = 15 * time.Millisecond

	if _, err := mgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "access-dead",
		RefreshToken: "refresh-dead",
		ExpiresAt:    time.Now().Add(-time.Minute),
		AccountID:    "acc",
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.RunAutoRefresh(ctx)
	}()

	waitFor(t, 2*time.Second, func() bool {
		acc, err := st.LoadOAuth(context.Background())
		return err == nil && acc != nil && acc.Status == store.OAuthReauth
	})
	time.Sleep(70 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatalf("permanent error kept retrying: calls = %d", calls.Load())
	}

	allow.Store(true)
	if _, err := mgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "access-relogged",
		RefreshToken: "refresh-relogged",
		ExpiresAt:    time.Now().Add(-time.Minute),
		AccountID:    "acc",
	}); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 2*time.Second, func() bool {
		acc, err := st.LoadOAuth(context.Background())
		return err == nil && acc != nil && acc.AccessToken == "access-resumed"
	})
	cancel()
	waitDone(t, done)

	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}
}

func TestAutoRefreshHandlesNoAccountLoginAndLogout(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-after-login",
			"refresh_token": "refresh-after-login",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	st := openStore(t)
	mgr := NewManager(st, oauth.NewClient(srv.URL))
	mgr.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr.autoCheck = 20 * time.Millisecond
	mgr.autoRetryInitial = 15 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.RunAutoRefresh(ctx)
	}()

	time.Sleep(60 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("calls without account = %d", calls.Load())
	}

	if _, err := mgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "access-new",
		RefreshToken: "refresh-new",
		ExpiresAt:    time.Now().Add(-time.Minute),
		AccountID:    "acc",
	}); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 2*time.Second, func() bool {
		return calls.Load() == 1
	})

	if err := mgr.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	cancel()
	waitDone(t, done)

	acc, err := st.LoadOAuth(context.Background())
	if err != nil || acc != nil {
		t.Fatalf("account after logout = %+v %v", acc, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls after logout = %d", calls.Load())
	}
}

func TestAutoRefreshBacksOffWhenUpstreamReturnsExpiredToken(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-stale",
			"refresh_token": "refresh-stale",
			"expires_in":    0,
		})
	}))
	defer srv.Close()

	st := openStore(t)
	mgr := NewManager(st, oauth.NewClient(srv.URL))
	mgr.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr.autoCheck = 20 * time.Millisecond
	mgr.autoRetryInitial = 40 * time.Millisecond
	mgr.autoRetryMax = 200 * time.Millisecond

	if _, err := mgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "access-old",
		RefreshToken: "refresh-old",
		ExpiresAt:    time.Now().Add(-time.Minute),
		AccountID:    "acc",
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.RunAutoRefresh(ctx)
	}()

	time.Sleep(150 * time.Millisecond)
	cancel()
	waitDone(t, done)

	got := calls.Load()
	if got < 2 || got > 4 {
		t.Fatalf("calls = %d, expected backed-off retries between 2 and 4", got)
	}
}

func TestAutoRefreshEmitsNotificationsWithFailureThrottle(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		switch {
		case n <= 2:
			http.Error(w, "temporary outage", http.StatusBadGateway)
		case n == 3:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-ok",
				"refresh_token": "refresh-ok",
				"expires_in":    1,
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		}
	}))
	defer srv.Close()

	st := openStore(t)
	mgr := NewManager(st, oauth.NewClient(srv.URL))
	mgr.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr.autoLead = time.Second
	mgr.autoInterval = time.Hour
	mgr.autoCheck = 15 * time.Millisecond
	mgr.autoRetryInitial = 15 * time.Millisecond
	mgr.autoRetryMax = 30 * time.Millisecond
	mgr.autoNotifyCooldown = time.Hour

	var mu sync.Mutex
	var events []AutoRefreshEvent
	mgr.OnAutoRefresh = func(_ context.Context, event AutoRefreshEvent) {
		mu.Lock()
		events = append(events, event)
		mu.Unlock()
	}

	if _, err := mgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "access-init",
		RefreshToken: "refresh-init",
		ExpiresAt:    time.Now().Add(-time.Minute),
		AccountID:    "acc",
		Email:        "notify@example.com",
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.RunAutoRefresh(ctx)
	}()

	waitFor(t, 4*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) >= 3
	})
	time.Sleep(60 * time.Millisecond)
	cancel()
	waitDone(t, done)

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 3 {
		t.Fatalf("events = %+v, want 3", events)
	}
	if events[0].Kind != AutoRefreshFailed || events[0].Email != "notify@example.com" {
		t.Fatalf("event[0] = %+v", events[0])
	}
	if events[1].Kind != AutoRefreshRefreshed || events[1].Email != "notify@example.com" || events[1].ExpiresAt.IsZero() {
		t.Fatalf("event[1] = %+v", events[1])
	}
	if events[2].Kind != AutoRefreshReauthRequired || events[2].Email != "notify@example.com" {
		t.Fatalf("event[2] = %+v", events[2])
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("auto-refresh loop did not exit")
	}
}

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
