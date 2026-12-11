package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
		want bool
	}{
		{"/status", "status", true},
		{"/STATUS@codex_gateway_bot", "status", true},
		{"  /refresh now  ", "refresh", true},
		{"/start", "start", true},
		{"hello", "", false},
		{"/", "", false},
		{"/@bot", "", false},
	}
	for _, tc := range cases {
		got, ok := parseCommand(tc.in)
		if ok != tc.want || got != tc.cmd {
			t.Fatalf("parseCommand(%q) = %q %v, want %q %v", tc.in, got, ok, tc.cmd, tc.want)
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
	if !strings.Contains(sent[0].Text, "/status") || !strings.Contains(sent[0].Text, "/refresh") {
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
