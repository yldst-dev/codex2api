package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"codex-gateway/internal/telegram"
)

func TestTelegramSaveTestUpdateAndDelete(t *testing.T) {
	botToken := "123456789:ABCDEFGHIJKLMNOPQRSTUVWXYZ012345678"
	var lastChatID, lastText string
	failNext := false
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChatID string `json:"chat_id"`
			Text   string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastChatID = body.ChatID
		lastText = body.Text
		if failNext {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: chat not found ` + botToken + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer tgSrv.Close()

	h := newHarness(t)
	h.srv.Telegram = telegram.NewClient(tgSrv.URL)
	changes := 0
	h.srv.OnTelegramChange = func() { changes++ }
	tok := h.setup("password123")

	rec, _ := h.do(http.MethodPost, "/api/telegram", "", map[string]string{"chat_id": "12345", "bot_token": botToken})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthed save = %d", rec.Code)
	}

	rec, _ = h.do(http.MethodPost, "/api/telegram", tok, map[string]string{"chat_id": "bad id", "bot_token": botToken})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid chat id = %d %s", rec.Code, rec.Body.String())
	}

	rec, _ = h.do(http.MethodPost, "/api/telegram", tok, map[string]string{"chat_id": "12345", "bot_token": "bad-token"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid bot token = %d %s", rec.Code, rec.Body.String())
	}

	rec, out := h.do(http.MethodPost, "/api/telegram", tok, map[string]string{"chat_id": "12345", "bot_token": botToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("save = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), botToken) {
		t.Fatalf("save response leaked bot token: %s", rec.Body.String())
	}
	tg := out["telegram"].(map[string]any)
	if tg["configured"] != true || tg["chat_id"] != "12345" || tg["has_bot_token"] != true {
		t.Fatalf("telegram state = %+v", tg)
	}

	rec, state := h.do(http.MethodGet, "/api/state", tok, nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), botToken) {
		t.Fatalf("state = %d %s", rec.Code, rec.Body.String())
	}
	stateTG := state["telegram"].(map[string]any)
	if stateTG["configured"] != true || stateTG["chat_id"] != "12345" {
		t.Fatalf("state telegram = %+v", stateTG)
	}

	rec, out = h.do(http.MethodPost, "/api/telegram", tok, map[string]string{"chat_id": "67890", "bot_token": ""})
	if rec.Code != http.StatusOK {
		t.Fatalf("update chat id keeping token = %d %s", rec.Code, rec.Body.String())
	}
	tg = out["telegram"].(map[string]any)
	if tg["configured"] != true || tg["chat_id"] != "67890" || tg["has_bot_token"] != true {
		t.Fatalf("updated state = %+v", tg)
	}

	rec, _ = h.do(http.MethodPost, "/api/telegram/test", tok, map[string]string{})
	if rec.Code != http.StatusOK {
		t.Fatalf("test send = %d %s", rec.Code, rec.Body.String())
	}
	if lastChatID != "67890" || !strings.Contains(lastText, "텔레그램 알림") {
		t.Fatalf("test message = %s %q", lastChatID, lastText)
	}

	failNext = true
	rec, _ = h.do(http.MethodPost, "/api/telegram/test", tok, map[string]string{})
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), botToken) {
		t.Fatalf("failed test send = %d %s", rec.Code, rec.Body.String())
	}

	rec, out = h.do(http.MethodPost, "/api/telegram/delete", tok, map[string]string{})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	tg = out["telegram"].(map[string]any)
	if tg["configured"] != false || tg["chat_id"] != "" || tg["has_bot_token"] != false {
		t.Fatalf("deleted state = %+v", tg)
	}
	if changes != 3 {
		t.Fatalf("OnTelegramChange calls = %d, want 3", changes)
	}
}
