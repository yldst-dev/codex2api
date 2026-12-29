package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-gateway/internal/store"
	"codex-gateway/internal/token"
)

func TestValidation(t *testing.T) {
	for _, valid := range []string{"123456789", "-1001234567890", "@codex_alerts"} {
		if err := ValidateChatID(valid); err != nil {
			t.Fatalf("ValidateChatID(%q) = %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "-", "abc", "123 456", "@ab", "@1bad", "123/456"} {
		if err := ValidateChatID(invalid); err == nil {
			t.Fatalf("ValidateChatID(%q) expected error", invalid)
		}
	}

	validTok := "123456789:ABCDEFGHIJKLMNOPQRSTUVWXYZ012345678"
	if err := ValidateBotToken(validTok); err != nil {
		t.Fatalf("ValidateBotToken valid = %v", err)
	}
	for _, invalid := range []string{
		"",
		"notatoken",
		"abc:ABCDEFGHIJKLMNOPQRSTUVWXYZ012345678",
		"123:short",
		"123456789:ABCDEFGHIJKLMNOPQRSTUVWXYZ01234/evil",
		"123456789:ABCDEFGHIJKLMNOPQRSTUVWXYZ01234?x=1",
		"123456789:ABCDEFGHIJKLMNOPQRSTUVWXYZ01234:extra",
	} {
		if err := ValidateBotToken(invalid); err == nil {
			t.Fatalf("ValidateBotToken(%q) expected error", invalid)
		}
	}
}

func TestSendAndErrorSanitization(t *testing.T) {
	botToken := "987654321:SecretTokenValue_0123456789abcdef"
	var gotPath string
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotBody)
		if gotBody["chat_id"] == "999" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: chat not found ` + botToken + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL)
	err := client.Send(context.Background(), store.TelegramConfig{ChatID: "12345", BotToken: botToken}, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/bot"+botToken+"/sendMessage" || gotBody["chat_id"] != "12345" || gotBody["text"] != "hello" {
		t.Fatalf("request = %s %+v", gotPath, gotBody)
	}

	var gotRaw map[string]any
	previewSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotRaw)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer previewSrv.Close()
	if err := NewClient(previewSrv.URL).SendNoPreview(context.Background(), store.TelegramConfig{ChatID: "12345", BotToken: botToken}, "https://auth.openai.com/oauth/authorize"); err != nil {
		t.Fatal(err)
	}
	opts, _ := gotRaw["link_preview_options"].(map[string]any)
	if gotRaw["chat_id"] != "12345" || opts["is_disabled"] != true {
		t.Fatalf("no-preview request = %+v", gotRaw)
	}

	err = client.Send(context.Background(), store.TelegramConfig{ChatID: "999", BotToken: botToken}, "hello")
	if err == nil || strings.Contains(err.Error(), botToken) || !strings.Contains(err.Error(), "chat not found") {
		t.Fatalf("api error = %v", err)
	}

	dead := NewClient("http://127.0.0.1:1")
	dead.HTTP.Timeout = 200 * time.Millisecond
	err = dead.Send(context.Background(), store.TelegramConfig{ChatID: "12345", BotToken: botToken}, "hello")
	if err == nil || strings.Contains(err.Error(), botToken) {
		t.Fatalf("network error leaked token: %v", err)
	}

	encoded := "987654321%3ASecretTokenValue_0123456789abcdef"
	secretOnly := "SecretTokenValue_0123456789abcdef"
	scrubbed := scrub("failed "+encoded+" and "+secretOnly, botToken)
	if strings.Contains(scrubbed, encoded) || strings.Contains(scrubbed, secretOnly) {
		t.Fatalf("scrub leaked encoded or partial token: %q", scrubbed)
	}
}

func TestNotifierSendsAutoRefreshEventsAndSkipsWhenUnconfigured(t *testing.T) {
	botToken := "111222333:SecretTokenValue_abcdef0123456789"
	var mu sync.Mutex
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChatID string `json:"chat_id"`
			Text   string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		texts = append(texts, body.Text)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir(), bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var logs bytes.Buffer
	notifier := &Notifier{
		Store:  st,
		Client: NewClient(srv.URL),
		Log:    slog.New(slog.NewTextHandler(&logs, nil)),
	}

	notifier.NotifyAutoRefresh(context.Background(), token.AutoRefreshEvent{
		Kind:      token.AutoRefreshRefreshed,
		Email:     "user@example.com",
		ExpiresAt: time.Now().Add(time.Hour),
	})
	if len(texts) != 0 {
		t.Fatalf("sent notification when unconfigured: %v", texts)
	}

	if err := st.SaveTelegram(context.Background(), store.TelegramConfig{
		ChatID:   "555666",
		BotToken: botToken,
	}); err != nil {
		t.Fatal(err)
	}

	notifier.NotifyAutoRefresh(context.Background(), token.AutoRefreshEvent{
		Kind:      token.AutoRefreshRefreshed,
		Email:     "user@example.com",
		ExpiresAt: time.Now().Add(10 * 24 * time.Hour),
	})
	notifier.NotifyAutoRefresh(context.Background(), token.AutoRefreshEvent{
		Kind:      token.AutoRefreshFailed,
		Email:     "user@example.com",
		ExpiresAt: time.Now().Add(time.Hour),
		RetryIn:   2 * time.Minute,
		Err:       errors.New("temporary token refresh error: oauth token endpoint status 502"),
	})
	notifier.NotifyAutoRefresh(context.Background(), token.AutoRefreshEvent{
		Kind:  token.AutoRefreshReauthRequired,
		Email: "user@example.com",
		Err:   token.ErrReauth,
	})

	mu.Lock()
	defer mu.Unlock()
	if len(texts) != 3 {
		t.Fatalf("sent count = %d, want 3", len(texts))
	}
	if !strings.Contains(texts[0], "자동 연장 완료") || !strings.Contains(texts[0], "user@example.com") {
		t.Fatalf("refreshed msg = %s", texts[0])
	}
	if !strings.Contains(texts[1], "자동 연장 실패") || !strings.Contains(texts[1], "2분 후") {
		t.Fatalf("failed msg = %s", texts[1])
	}
	if !strings.Contains(texts[2], "재로그인 필요") || !strings.Contains(texts[2], "/login") {
		t.Fatalf("reauth msg = %s", texts[2])
	}
	if strings.Contains(logs.String(), botToken) {
		t.Fatalf("logs leaked bot token: %s", logs.String())
	}
}
