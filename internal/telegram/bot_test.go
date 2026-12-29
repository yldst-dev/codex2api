package telegram

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex-gateway/internal/apikey"
	"codex-gateway/internal/oauth"
	"codex-gateway/internal/store"
	"codex-gateway/internal/token"
	"codex-gateway/internal/update"
)

func TestParseCommandAndAuthorization(t *testing.T) {
	cases := []struct {
		in   string
		cmd  string
		args string
		want bool
	}{
		{"/status", "status", "", true},
		{"/STATUS@codex_gateway_bot", "status", "", true},
		{"  /refresh now  ", "refresh", "now", true},
		{"/login", "login", "", true},
		{"/login@mybot cancel", "login", "cancel", true},
		{"/login\nhttp://localhost:1455/auth/callback?code=a&state=b", "login", "http://localhost:1455/auth/callback?code=a&state=b", true},
		{"/auth/callback?code=a&state=b", "", "", false},
		{"/start", "start", "", true},
		{"hello", "", "", false},
		{"/", "", "", false},
		{"/@bot", "", "", false},
	}
	for _, tc := range cases {
		got, args, ok := parseCommand(tc.in)
		if ok != tc.want || got != tc.cmd || args != tc.args {
			t.Fatalf("parseCommand(%q) = %q %q %v, want %q %q %v", tc.in, got, args, ok, tc.cmd, tc.args, tc.want)
		}
	}

	dmAllowed := &Message{Chat: Chat{ID: 12345}, From: &User{ID: 12345}}
	dmStranger := &Message{Chat: Chat{ID: 99999}, From: &User{ID: 99999}}
	groupWithUser := &Message{Chat: Chat{ID: -10012345}, From: &User{ID: 12345}}
	botSender := &Message{Chat: Chat{ID: 12345}, From: &User{ID: 12345, IsBot: true}}
	if !isAuthorized(dmAllowed, "12345") {
		t.Fatal("authorized DM rejected")
	}
	if isAuthorized(dmStranger, "12345") || isAuthorized(groupWithUser, "12345") || isAuthorized(botSender, "12345") {
		t.Fatal("unauthorized user or group accepted")
	}
	if !isAuthorized(groupWithUser, "-10012345") || isAuthorized(dmAllowed, "-10012345") {
		t.Fatal("group chat authorization failed")
	}
	if !isAuthorized(&Message{Chat: Chat{Username: "Codex_Alerts"}}, "@codex_alerts") {
		t.Fatal("channel username authorization failed")
	}
}

func TestBotAutoRegistersCommandsExecutesAndIgnoresUnauthorized(t *testing.T) {
	botToken1 := "123456789:BotSecretTokenOne_0123456789abcdef"
	botToken2 := "987654321:BotSecretTokenTwo_0123456789abcdef"

	var mu sync.Mutex
	var registeredTokens []string
	var registeredCommands []BotCommand
	var sent []struct {
		ChatID string
		Text   string
	}
	var queue []Update
	var oauthCalls atomic.Int32

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/setMyCommands"):
			var body struct {
				Commands []BotCommand `json:"commands"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			tok := strings.TrimPrefix(strings.TrimSuffix(r.URL.Path, "/setMyCommands"), "/bot")
			mu.Lock()
			registeredTokens = append(registeredTokens, tok)
			registeredCommands = body.Commands
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			var body struct {
				Offset int64 `json:"offset"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			var batch []Update
			var rest []Update
			for _, u := range queue {
				if u.UpdateID >= body.Offset {
					batch = append(batch, u)
				}
			}
			queue = rest
			mu.Unlock()
			if len(batch) == 0 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": batch})
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var body struct {
				ChatID string `json:"chat_id"`
				Text   string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sent = append(sent, struct {
				ChatID string
				Text   string
			}{ChatID: body.ChatID, Text: body.Text})
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer tgSrv.Close()

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oauthCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-rotated-secret-value",
			"refresh_token": "refresh-rotated-secret-value",
			"expires_in":    7200,
		})
	}))
	defer oauthSrv.Close()

	updSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"tag_name":"v0.7.0","html_url":"https://github.com/%s/releases/tag/v0.7.0","published_at":"2026-12-12T00:00:00Z"}`, update.Repo)
	}))
	defer updSrv.Close()

	master := bytes.Repeat([]byte{8}, 32)
	st, err := store.Open(t.TempDir(), master)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	tokMgr := token.NewManager(st, oauth.NewClient(oauthSrv.URL))
	if _, err := tokMgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "access-initial-secret-value",
		RefreshToken: "refresh-initial-secret-value",
		ExpiresAt:    time.Now().Add(10 * 24 * time.Hour),
		AccountID:    "acc_123",
		Email:        "owner@example.com",
		PlanType:     "plus",
	}); err != nil {
		t.Fatal(err)
	}

	keySvc := apikey.NewService(st, master, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	createdKey, err := keySvc.Create(context.Background(), "laptop")
	if err != nil {
		t.Fatal(err)
	}

	updClient := update.NewClient()
	updClient.APIBase = updSrv.URL
	updClient.AllowHTTP = true

	var logs safeBuf
	bot := &Bot{
		Store:        st,
		Client:       NewClient(tgSrv.URL),
		Tokens:       tokMgr,
		Keys:         keySvc,
		Updates:      updClient,
		GatewayAddr:  func() string { return "127.0.0.1:8080" },
		Version:      "v0.6.0",
		Log:          slog.New(slog.NewTextHandler(&logs, nil)),
		pollTimeout:  1,
		idleInterval: 20 * time.Millisecond,
		retryInitial: 15 * time.Millisecond,
		retryMax:     60 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		bot.Run(ctx)
	}()

	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	if len(registeredTokens) != 0 {
		mu.Unlock()
		t.Fatalf("registered before config saved: %v", registeredTokens)
	}
	mu.Unlock()

	nowUnix := time.Now().Unix()
	mu.Lock()
	queue = []Update{
		{UpdateID: 1, Message: &Message{Date: nowUnix, Chat: Chat{ID: 99999}, From: &User{ID: 99999}, Text: "/status"}},
		{UpdateID: 2, Message: &Message{Date: nowUnix - 600, Chat: Chat{ID: 12345}, From: &User{ID: 12345}, Text: "/refresh"}},
		{UpdateID: 3, Message: &Message{Date: nowUnix, Chat: Chat{ID: 12345}, From: &User{ID: 12345}, Text: "plain message"}},
		{UpdateID: 4, Message: &Message{Date: nowUnix, Chat: Chat{ID: 12345}, From: &User{ID: 12345}, Text: "/help"}},
		{UpdateID: 5, Message: &Message{Date: nowUnix, Chat: Chat{ID: 12345}, From: &User{ID: 12345}, Text: "/status@mybot"}},
		{UpdateID: 6, Message: &Message{Date: nowUnix, Chat: Chat{ID: 12345}, From: &User{ID: 12345}, Text: "/keys"}},
		{UpdateID: 7, Message: &Message{Date: nowUnix, Chat: Chat{ID: 12345}, From: &User{ID: 12345}, Text: "/refresh"}},
		{UpdateID: 8, Message: &Message{Date: nowUnix, Chat: Chat{ID: 12345}, From: &User{ID: 12345}, Text: "/update"}},
		{UpdateID: 9, Message: &Message{Date: nowUnix, Chat: Chat{ID: 12345}, From: &User{ID: 12345}, Text: "/unknown"}},
	}
	mu.Unlock()

	if err := st.SaveTelegram(context.Background(), store.TelegramConfig{
		ChatID:   "12345",
		BotToken: botToken1,
	}); err != nil {
		t.Fatal(err)
	}
	bot.NotifyConfigChanged()

	waitUntil(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(sent) >= 6
	})

	if err := st.SaveTelegram(context.Background(), store.TelegramConfig{
		ChatID:   "12345",
		BotToken: botToken2,
	}); err != nil {
		t.Fatal(err)
	}
	bot.NotifyConfigChanged()

	waitUntil(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(registeredTokens) >= 2
	})

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("bot loop did not exit")
	}

	if oauthCalls.Load() != 1 {
		t.Fatalf("oauth refresh calls = %d, want 1", oauthCalls.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(registeredTokens) != 2 || registeredTokens[0] != botToken1 || registeredTokens[1] != botToken2 {
		t.Fatalf("registered tokens = %v", registeredTokens)
	}
	if len(registeredCommands) != len(DefaultCommands()) {
		t.Fatalf("registered commands = %+v", registeredCommands)
	}
	if len(sent) != 6 {
		t.Fatalf("sent count = %d, want 6: %+v", len(sent), sent)
	}
	for _, msg := range sent {
		if msg.ChatID != "12345" {
			t.Fatalf("replied to unexpected chat %s", msg.ChatID)
		}
		for _, secret := range []string{
			"access-initial-secret-value",
			"refresh-initial-secret-value",
			"access-rotated-secret-value",
			"refresh-rotated-secret-value",
			createdKey.Key,
			botToken1,
			botToken2,
		} {
			if strings.Contains(msg.Text, secret) {
				t.Fatalf("reply leaked secret %s: %s", secret, msg.Text)
			}
		}
	}
	if !strings.Contains(sent[0].Text, "/status") || !strings.Contains(sent[0].Text, "/refresh") || !strings.Contains(sent[0].Text, "/login") {
		t.Fatalf("help reply = %s", sent[0].Text)
	}
	if !strings.Contains(sent[1].Text, "127.0.0.1:8080") || !strings.Contains(sent[1].Text, "owner@example.com") || !strings.Contains(sent[1].Text, "다음 자동 연장") {
		t.Fatalf("status reply = %s", sent[1].Text)
	}
	if !strings.Contains(sent[2].Text, "laptop") || !strings.Contains(sent[2].Text, createdKey.Prefix) {
		t.Fatalf("keys reply = %s", sent[2].Text)
	}
	if !strings.Contains(sent[3].Text, "토큰 연장 완료") {
		t.Fatalf("refresh reply = %s", sent[3].Text)
	}
	if !strings.Contains(sent[4].Text, "v0.7.0") {
		t.Fatalf("update reply = %s", sent[4].Text)
	}
	if !strings.Contains(sent[5].Text, "알 수 없는 명령어") {
		t.Fatalf("unknown reply = %s", sent[5].Text)
	}
	logText := logs.String()
	for _, secret := range []string{botToken1, botToken2, "access-rotated-secret-value", "refresh-rotated-secret-value"} {
		if strings.Contains(logText, secret) {
			t.Fatalf("logs leaked %s: %s", secret, logText)
		}
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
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

type safeBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestBotLoginManualFlowAfterReauth(t *testing.T) {
	botToken := "123456789:BotSecretTokenLogin_0123456789abcdef"
	authCode1 := "secret-auth-code-one"
	authCode2 := "secret-auth-code-two"

	type sentMsg struct {
		ChatID          string
		Text            string
		PreviewDisabled bool
	}

	var mu sync.Mutex
	var sent []sentMsg
	var queue []Update
	var nextUpdateID int64 = 1
	push := func(fromID, chatID int64, text string) {
		mu.Lock()
		queue = append(queue, Update{
			UpdateID: nextUpdateID,
			Message: &Message{
				Date: time.Now().Unix(),
				Chat: Chat{ID: chatID},
				From: &User{ID: fromID},
				Text: text,
			},
		})
		nextUpdateID++
		mu.Unlock()
	}

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/setMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			var body struct {
				Offset int64 `json:"offset"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			var batch []Update
			for _, u := range queue {
				if u.UpdateID >= body.Offset {
					batch = append(batch, u)
				}
			}
			queue = nil
			mu.Unlock()
			if len(batch) == 0 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(15 * time.Millisecond):
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": batch})
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var body struct {
				ChatID             string `json:"chat_id"`
				Text               string `json:"text"`
				LinkPreviewOptions *struct {
					IsDisabled bool `json:"is_disabled"`
				} `json:"link_preview_options"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sent = append(sent, sentMsg{
				ChatID:          body.ChatID,
				Text:            body.Text,
				PreviewDisabled: body.LinkPreviewOptions != nil && body.LinkPreviewOptions.IsDisabled,
			})
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer tgSrv.Close()

	var oauthMu sync.Mutex
	var lastChallenge string
	var exchangeCount int
	idToken := testIDToken(t, "relogged@example.com", "acc_relogged", "pro")
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		grant := r.Form.Get("grant_type")
		if grant == "refresh_token" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		if grant != "authorization_code" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		verifier := r.Form.Get("code_verifier")
		oauthMu.Lock()
		wantChallenge := lastChallenge
		exchangeCount++
		oauthMu.Unlock()
		if oauth.CodeChallenge(verifier) != wantChallenge {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-relogged-secret-value",
			"refresh_token": "refresh-relogged-secret-value",
			"id_token":      idToken,
			"expires_in":    7200,
		})
	}))
	defer oauthSrv.Close()

	master := bytes.Repeat([]byte{4}, 32)
	st, err := store.Open(t.TempDir(), master)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveTelegram(context.Background(), store.TelegramConfig{
		ChatID:   "12345",
		BotToken: botToken,
	}); err != nil {
		t.Fatal(err)
	}

	oauthClient := oauth.NewClient(oauthSrv.URL)
	tokMgr := token.NewManager(st, oauthClient)
	if _, err := tokMgr.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "access-expired-secret",
		RefreshToken: "refresh-expired-secret",
		ExpiresAt:    time.Now().Add(time.Hour),
		AccountID:    "acc_old",
		Email:        "expired@example.com",
		PlanType:     "plus",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tokMgr.ForceRefresh(context.Background()); !errors.Is(err, token.ErrReauth) {
		t.Fatalf("expected ErrReauth, got %v", err)
	}

	var logs safeBuf
	bot := &Bot{
		Store:        st,
		Client:       NewClient(tgSrv.URL),
		Tokens:       tokMgr,
		OAuth:        oauthClient,
		Log:          slog.New(slog.NewTextHandler(&logs, nil)),
		pollTimeout:  1,
		idleInterval: 20 * time.Millisecond,
		retryInitial: 15 * time.Millisecond,
		retryMax:     60 * time.Millisecond,
		listenCallback: func() (net.Listener, error) {
			return nil, errors.New("port busy")
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		bot.Run(ctx)
	}()

	waitSent := func(n int) sentMsg {
		t.Helper()
		waitUntil(t, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(sent) >= n
		})
		mu.Lock()
		defer mu.Unlock()
		return sent[n-1]
	}

	push(12345, 12345, "/status")
	msg := waitSent(1)
	if !strings.Contains(msg.Text, "재로그인 필요") || !strings.Contains(msg.Text, "/login") {
		t.Fatalf("status reply = %s", msg.Text)
	}

	push(12345, 12345, "/refresh")
	msg = waitSent(2)
	if !strings.Contains(msg.Text, "재로그인 필요") || !strings.Contains(msg.Text, "/login") {
		t.Fatalf("refresh reply = %s", msg.Text)
	}

	push(12345, 12345, "http://localhost:1455/auth/callback?code="+authCode1+"&state=stale")
	msg = waitSent(3)
	if !strings.Contains(msg.Text, "진행 중인 Codex 로그인이 없거나 만료") {
		t.Fatalf("stale callback reply = %s", msg.Text)
	}

	push(12345, 12345, "/login")
	msg = waitSent(4)
	if !msg.PreviewDisabled || !strings.Contains(msg.Text, oauth.AuthorizeURL) {
		t.Fatalf("login start reply = %+v", msg)
	}
	state1, challenge1 := extractAuthParams(t, msg.Text)
	oauthMu.Lock()
	lastChallenge = challenge1
	oauthMu.Unlock()

	push(12345, 12345, "plain message during login")
	push(99999, 99999, "http://localhost:1455/auth/callback?code="+authCode1+"&state="+state1)
	push(12345, 12345, "http://localhost:1455/auth/callback?code="+authCode1+"&state=wrongstate")
	msg = waitSent(5)
	if !strings.Contains(msg.Text, "state 값이 현재 진행 중인 로그인과 맞지 않습니다") {
		t.Fatalf("wrong state reply = %s", msg.Text)
	}

	push(12345, 12345, "http://localhost:1455/auth/callback?code="+authCode1+"&state="+state1)
	msg = waitSent(6)
	if !strings.Contains(msg.Text, "Codex 로그인 완료") || !strings.Contains(msg.Text, "relogged@example.com") || !strings.Contains(msg.Text, "pro") || !strings.Contains(msg.Text, "다음 자동 연장") {
		t.Fatalf("login complete reply = %s", msg.Text)
	}

	acc, err := tokMgr.Account(context.Background())
	if err != nil || acc == nil || acc.Status != store.OAuthActive || acc.Email != "relogged@example.com" || acc.AccountID != "acc_relogged" {
		t.Fatalf("saved account = %+v, err = %v", acc, err)
	}

	push(12345, 12345, "http://localhost:1455/auth/callback?code="+authCode1+"&state="+state1)
	msg = waitSent(7)
	if !strings.Contains(msg.Text, "진행 중인 Codex 로그인이 없거나 만료") {
		t.Fatalf("replay callback reply = %s", msg.Text)
	}

	push(12345, 12345, "/login")
	msg = waitSent(8)
	state2, challenge2 := extractAuthParams(t, msg.Text)
	oauthMu.Lock()
	lastChallenge = challenge2
	oauthMu.Unlock()

	push(12345, 12345, "/login /auth/callback?code="+authCode2+"&state="+state2)
	msg = waitSent(9)
	if !strings.Contains(msg.Text, "Codex 로그인 완료") {
		t.Fatalf("login arg complete reply = %s", msg.Text)
	}

	push(12345, 12345, "/login")
	_ = waitSent(10)
	push(12345, 12345, "/login cancel")
	msg = waitSent(11)
	if !strings.Contains(msg.Text, "취소했습니다") {
		t.Fatalf("cancel reply = %s", msg.Text)
	}
	push(12345, 12345, "/login cancel")
	msg = waitSent(12)
	if !strings.Contains(msg.Text, "진행 중인 Codex 로그인이 없습니다") {
		t.Fatalf("second cancel reply = %s", msg.Text)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("bot loop did not exit")
	}

	oauthMu.Lock()
	gotExchanges := exchangeCount
	oauthMu.Unlock()
	if gotExchanges != 2 {
		t.Fatalf("exchangeCount = %d, want 2", gotExchanges)
	}

	mu.Lock()
	allSent := append([]sentMsg(nil), sent...)
	mu.Unlock()
	if len(allSent) != 12 {
		t.Fatalf("sent count = %d, want 12", len(allSent))
	}
	secrets := []string{
		authCode1,
		authCode2,
		"access-relogged-secret-value",
		"refresh-relogged-secret-value",
		idToken,
		botToken,
	}
	for _, s := range allSent {
		for _, secret := range secrets {
			if strings.Contains(s.Text, secret) {
				t.Fatalf("reply leaked %s: %s", secret, s.Text)
			}
		}
	}
	logText := logs.String()
	for _, secret := range secrets {
		if strings.Contains(logText, secret) {
			t.Fatalf("logs leaked %s: %s", secret, logText)
		}
	}
}

func TestBotLoginAutoCallbackAndExpiry(t *testing.T) {
	botToken := "123456789:BotSecretTokenAuto_0123456789abcdef"

	var mu sync.Mutex
	var sent []string
	var queue []Update
	var nextUpdateID int64 = 1
	push := func(text string) {
		mu.Lock()
		queue = append(queue, Update{
			UpdateID: nextUpdateID,
			Message: &Message{
				Date: time.Now().Unix(),
				Chat: Chat{ID: 12345},
				From: &User{ID: 12345},
				Text: text,
			},
		})
		nextUpdateID++
		mu.Unlock()
	}

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/setMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			var body struct {
				Offset int64 `json:"offset"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			var batch []Update
			for _, u := range queue {
				if u.UpdateID >= body.Offset {
					batch = append(batch, u)
				}
			}
			queue = nil
			mu.Unlock()
			if len(batch) == 0 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(15 * time.Millisecond):
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": batch})
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var body struct {
				Text string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sent = append(sent, body.Text)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer tgSrv.Close()

	idToken := testIDToken(t, "auto@example.com", "acc_auto", "plus")
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-auto-secret",
			"refresh_token": "refresh-auto-secret",
			"id_token":      idToken,
			"expires_in":    3600,
		})
	}))
	defer oauthSrv.Close()

	master := bytes.Repeat([]byte{5}, 32)
	st, err := store.Open(t.TempDir(), master)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveTelegram(context.Background(), store.TelegramConfig{
		ChatID:   "12345",
		BotToken: botToken,
	}); err != nil {
		t.Fatal(err)
	}

	var lnMu sync.Mutex
	var callbackAddr string
	oauthClient := oauth.NewClient(oauthSrv.URL)
	tokMgr := token.NewManager(st, oauthClient)
	bot := &Bot{
		Store:        st,
		Client:       NewClient(tgSrv.URL),
		Tokens:       tokMgr,
		OAuth:        oauthClient,
		Log:          slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		pollTimeout:  1,
		idleInterval: 20 * time.Millisecond,
		retryInitial: 15 * time.Millisecond,
		retryMax:     60 * time.Millisecond,
		loginTTL:     2 * time.Second,
		listenCallback: func() (net.Listener, error) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			lnMu.Lock()
			callbackAddr = ln.Addr().String()
			lnMu.Unlock()
			return ln, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		bot.Run(ctx)
	}()

	waitSent := func(n int) string {
		t.Helper()
		waitUntil(t, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(sent) >= n
		})
		mu.Lock()
		defer mu.Unlock()
		return sent[n-1]
	}

	push("/login")
	startMsg := waitSent(1)
	if !strings.Contains(startMsg, "자동으로 완료됩니다") {
		t.Fatalf("auto callback start msg = %s", startMsg)
	}
	state, _ := extractAuthParams(t, startMsg)

	lnMu.Lock()
	addr := callbackAddr
	lnMu.Unlock()
	resp, err := http.Get("http://" + addr + "/auth/callback?code=x&state=forged")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("forged callback status = %d", resp.StatusCode)
	}

	resp, err = http.Get("http://" + addr + "/auth/callback?code=auto-code&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid callback status = %d", resp.StatusCode)
	}

	doneMsg := waitSent(2)
	if !strings.Contains(doneMsg, "Codex 로그인 완료") || !strings.Contains(doneMsg, "auto@example.com") {
		t.Fatalf("auto callback complete msg = %s", doneMsg)
	}
	acc, err := tokMgr.Account(context.Background())
	if err != nil || acc == nil || acc.Status != store.OAuthActive || acc.Email != "auto@example.com" {
		t.Fatalf("account = %+v, err = %v", acc, err)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("bot loop did not exit")
	}

	expBot := &Bot{
		Store:        st,
		Client:       NewClient(tgSrv.URL),
		Tokens:       tokMgr,
		OAuth:        oauthClient,
		Log:          slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		pollTimeout:  1,
		idleInterval: 20 * time.Millisecond,
		retryInitial: 15 * time.Millisecond,
		retryMax:     60 * time.Millisecond,
		loginTTL:     60 * time.Millisecond,
		listenCallback: func() (net.Listener, error) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			lnMu.Lock()
			callbackAddr = ln.Addr().String()
			lnMu.Unlock()
			return ln, nil
		},
	}

	expCtx, expCancel := context.WithCancel(context.Background())
	expDone := make(chan struct{})
	go func() {
		defer close(expDone)
		expBot.Run(expCtx)
	}()

	push("/login")
	expStart := waitSent(3)
	expState, _ := extractAuthParams(t, expStart)
	lnMu.Lock()
	expAddr := callbackAddr
	lnMu.Unlock()

	waitUntil(t, 2*time.Second, func() bool {
		conn, err := net.DialTimeout("tcp", expAddr, 20*time.Millisecond)
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	})

	push("http://localhost:1455/auth/callback?code=late&state=" + expState)
	expReply := waitSent(4)
	if !strings.Contains(expReply, "진행 중인 Codex 로그인이 없거나 만료") {
		t.Fatalf("expired callback reply = %s", expReply)
	}

	expCancel()
	select {
	case <-expDone:
	case <-time.After(2 * time.Second):
		t.Fatal("expiry bot loop did not exit")
	}
}

func extractAuthParams(t *testing.T, text string) (string, string) {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, oauth.AuthorizeURL) {
			u, err := url.Parse(line)
			if err != nil {
				t.Fatalf("parse authorize url: %v", err)
			}
			state := u.Query().Get("state")
			challenge := u.Query().Get("code_challenge")
			if state == "" || challenge == "" {
				t.Fatalf("missing state or code_challenge in %s", line)
			}
			return state, challenge
		}
	}
	t.Fatalf("authorize url not found in %s", text)
	return "", ""
}

func testIDToken(t *testing.T, email, accountID, plan string) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payloadRaw, err := json.Marshal(map[string]any{
		"sub":   "user_1",
		"email": email,
		"exp":   time.Now().Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": accountID,
			"chatgpt_user_id":    "u_1",
			"chatgpt_plan_type":  plan,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString(payloadRaw)
	return header + "." + payload + ".sig"
}

type stubUpdater struct {
	mu      sync.Mutex
	can     bool
	results []struct {
		res      UpdateApplyResult
		err      error
		doneErr  error
		callDone bool
	}
	calls int
}

func (s *stubUpdater) CanApplyUpdate() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.can
}

func (s *stubUpdater) ApplyUpdate(ctx context.Context, onDone func(target string, err error)) (UpdateApplyResult, error) {
	s.mu.Lock()
	idx := s.calls
	s.calls++
	if idx >= len(s.results) {
		s.mu.Unlock()
		return UpdateApplyResult{}, errors.New("unexpected call")
	}
	step := s.results[idx]
	s.mu.Unlock()
	if step.callDone && onDone != nil {
		go func() {
			time.Sleep(25 * time.Millisecond)
			onDone(step.res.Target, step.doneErr)
		}()
	}
	return step.res, step.err
}

func TestBotUpdateApplyCommands(t *testing.T) {
	botToken := "123456789:BotSecretTokenUpd_0123456789abcdef"

	var mu sync.Mutex
	var sent []string
	var queue []Update
	var nextUpdateID int64 = 1
	push := func(fromID, chatID int64, text string) {
		mu.Lock()
		queue = append(queue, Update{
			UpdateID: nextUpdateID,
			Message: &Message{
				Date: time.Now().Unix(),
				Chat: Chat{ID: chatID},
				From: &User{ID: fromID},
				Text: text,
			},
		})
		nextUpdateID++
		mu.Unlock()
	}

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/setMyCommands"):
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			var body struct {
				Offset int64 `json:"offset"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			var batch []Update
			for _, u := range queue {
				if u.UpdateID >= body.Offset {
					batch = append(batch, u)
				}
			}
			queue = nil
			mu.Unlock()
			if len(batch) == 0 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(15 * time.Millisecond):
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": batch})
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var body struct {
				Text string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sent = append(sent, body.Text)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer tgSrv.Close()

	updSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"tag_name":"v0.7.5","html_url":"https://github.com/%s/releases/tag/v0.7.5","published_at":"2026-12-29T00:00:00Z"}`, update.Repo)
	}))
	defer updSrv.Close()

	st, err := store.Open(t.TempDir(), bytes.Repeat([]byte{6}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveTelegram(context.Background(), store.TelegramConfig{
		ChatID:   "12345",
		BotToken: botToken,
	}); err != nil {
		t.Fatal(err)
	}

	updClient := update.NewClient()
	updClient.APIBase = updSrv.URL
	updClient.AllowHTTP = true

	updater := &stubUpdater{
		can: true,
		results: []struct {
			res      UpdateApplyResult
			err      error
			doneErr  error
			callDone bool
		}{
			{res: UpdateApplyResult{Current: "v0.7.4", Target: "v0.7.5", Mode: "systemd"}},
			{res: UpdateApplyResult{Current: "v0.7.4", Target: "v0.7.5", Mode: "self"}, callDone: true},
			{res: UpdateApplyResult{Current: "v0.7.4", Target: "v0.7.5", Mode: "self"}, doneErr: errors.New("checksum mismatch"), callDone: true},
			{res: UpdateApplyResult{Current: "v0.7.4"}, err: ErrUpdateBusy},
			{res: UpdateApplyResult{Current: "v0.7.5"}, err: ErrAlreadyLatest},
			{res: UpdateApplyResult{Current: "dev"}, err: ErrUpdateDevBuild},
			{res: UpdateApplyResult{Current: "v0.7.4"}, err: ErrUpdateUnsupported},
		},
	}

	bot := &Bot{
		Store:        st,
		Client:       NewClient(tgSrv.URL),
		Updates:      updClient,
		Updater:      updater,
		Version:      "v0.7.4",
		Log:          slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		pollTimeout:  1,
		idleInterval: 20 * time.Millisecond,
		retryInitial: 15 * time.Millisecond,
		retryMax:     60 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		bot.Run(ctx)
	}()

	waitSent := func(n int) string {
		t.Helper()
		waitUntil(t, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(sent) >= n
		})
		mu.Lock()
		defer mu.Unlock()
		return sent[n-1]
	}

	push(99999, 99999, "/update apply")
	push(99999, 99999, "/update_apply")

	push(12345, 12345, "/update")
	msg := waitSent(1)
	if !strings.Contains(msg, "/update apply") || !strings.Contains(msg, "/update_apply") || !strings.Contains(msg, "v0.7.5") {
		t.Fatalf("check reply = %s", msg)
	}

	push(12345, 12345, "/update apply")
	msg = waitSent(2)
	if !strings.Contains(msg, "업데이트를 요청했습니다") || !strings.Contains(msg, "systemd") || !strings.Contains(msg, "v0.7.5") {
		t.Fatalf("systemd apply reply = %s", msg)
	}

	push(12345, 12345, "/update_apply")
	msg = waitSent(3)
	if !strings.Contains(msg, "업데이트를 시작합니다") || !strings.Contains(msg, "v0.7.5") {
		t.Fatalf("self apply start reply = %s", msg)
	}
	msg = waitSent(4)
	if !strings.Contains(msg, "업데이트 설치 완료") || !strings.Contains(msg, "v0.7.5") {
		t.Fatalf("self apply done reply = %s", msg)
	}

	push(12345, 12345, "/update now")
	_ = waitSent(5)
	msg = waitSent(6)
	if !strings.Contains(msg, "업데이트 설치 실패") || !strings.Contains(msg, "checksum mismatch") {
		t.Fatalf("self apply fail reply = %s", msg)
	}

	push(12345, 12345, "/update install")
	msg = waitSent(7)
	if !strings.Contains(msg, "이미 진행 중") {
		t.Fatalf("busy reply = %s", msg)
	}

	push(12345, 12345, "/update 적용")
	msg = waitSent(8)
	if !strings.Contains(msg, "이미 최신 버전") {
		t.Fatalf("already latest reply = %s", msg)
	}

	push(12345, 12345, "/update 실행")
	msg = waitSent(9)
	if !strings.Contains(msg, "개발 빌드") {
		t.Fatalf("dev reply = %s", msg)
	}

	push(12345, 12345, "/update apply")
	msg = waitSent(10)
	if !strings.Contains(msg, "자동 업데이트할 수 없습니다") {
		t.Fatalf("unsupported reply = %s", msg)
	}

	push(12345, 12345, "/update unknownarg")
	msg = waitSent(11)
	if !strings.Contains(msg, "사용법") {
		t.Fatalf("usage reply = %s", msg)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("bot loop did not exit")
	}

	updater.mu.Lock()
	gotCalls := updater.calls
	updater.mu.Unlock()
	if gotCalls != 7 {
		t.Fatalf("updater calls = %d, want 7", gotCalls)
	}
}
