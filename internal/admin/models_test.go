package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"codex-gateway/internal/oauth"
)

func TestAdminLiveModels(t *testing.T) {
	var sawAuth, sawAccount, sawHost, sawQuery string
	upstreamStatus := http.StatusOK
	upstreamBody := `{"models":[
		{"slug":"gpt-6.3-astra","display_name":"GPT 6.3 Astra","description":"최신 모델","visibility":"list","context_window":272000,"input_modalities":["text","image"],"default_reasoning_level":"medium","supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"high"}],"additional_speed_tiers":["fast"],"service_tiers":[{"id":"priority","name":"Fast","description":"2x speed, increased usage"}]},
		{"slug":"gpt-hidden","visibility":"hide","input_modalities":["text"],"service_tiers":["default"]}
	]}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		sawAccount = r.Header.Get("chatgpt-account-id")
		sawHost = r.Host
		sawQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(upstreamStatus)
		_, _ = w.Write([]byte(upstreamBody))
	}))
	defer upstream.Close()

	h := newHarness(t)
	h.srv.ModelsURL = upstream.URL + "/backend-api/codex/models"
	tok := h.setup("password123")

	unauth, _ := h.do(http.MethodGet, "/api/models", "", nil)
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth models = %d", unauth.Code)
	}

	disconnected, _ := h.do(http.MethodGet, "/api/models", tok, nil)
	if disconnected.Code != http.StatusOK {
		t.Fatalf("disconnected = %d %s", disconnected.Code, disconnected.Body.String())
	}
	var discResp struct {
		Connected bool            `json:"connected"`
		Error     string          `json:"error"`
		Models    []liveModelItem `json:"models"`
	}
	if err := json.Unmarshal(disconnected.Body.Bytes(), &discResp); err != nil {
		t.Fatal(err)
	}
	if discResp.Connected || discResp.Error == "" || len(discResp.Models) != 0 {
		t.Fatalf("disconnected payload = %+v", discResp)
	}

	if _, err := h.srv.Tokens.SaveLogin(context.Background(), &oauth.Token{
		AccessToken:  "secret-oauth-token-123456",
		RefreshToken: "secret-refresh-token-123456",
		ExpiresAt:    time.Now().Add(time.Hour),
		AccountID:    "acc_live_1",
		Email:        "user@example.com",
	}); err != nil {
		t.Fatal(err)
	}

	okRes, _ := h.do(http.MethodGet, "/api/models", tok, nil)
	if okRes.Code != http.StatusOK {
		t.Fatalf("connected = %d %s", okRes.Code, okRes.Body.String())
	}
	if strings.Contains(okRes.Body.String(), "secret-oauth-token-123456") {
		t.Fatal("oauth token leaked in response")
	}
	if sawAuth != "Bearer secret-oauth-token-123456" || sawAccount != "acc_live_1" || sawHost != "chatgpt.com" || !strings.Contains(sawQuery, "client_version=") {
		t.Fatalf("upstream headers = auth=%q acc=%q host=%q query=%q", sawAuth, sawAccount, sawHost, sawQuery)
	}
	var liveResp struct {
		Connected     bool            `json:"connected"`
		ClientVersion string          `json:"client_version"`
		FetchedAt     string          `json:"fetched_at"`
		Models        []liveModelItem `json:"models"`
	}
	if err := json.Unmarshal(okRes.Body.Bytes(), &liveResp); err != nil {
		t.Fatal(err)
	}
	if !liveResp.Connected || liveResp.ClientVersion == "" || liveResp.FetchedAt == "" || len(liveResp.Models) != 2 {
		t.Fatalf("liveResp = %+v", liveResp)
	}
	first := liveResp.Models[0]
	if first.ID != "gpt-6.3-astra" || first.ContextWindow != 272000 || !first.FastSupported || len(first.ReasoningLevels) != 3 {
		t.Fatalf("first model = %+v", first)
	}

	upstreamStatus = http.StatusBadGateway
	upstreamBody = `{"error":"secret-oauth-token-123456"}`
	failRes, _ := h.do(http.MethodGet, "/api/models", tok, nil)
	if failRes.Code != http.StatusBadGateway || strings.Contains(failRes.Body.String(), "secret-oauth-token-123456") {
		t.Fatalf("upstream fail = %d %s", failRes.Code, failRes.Body.String())
	}
}
