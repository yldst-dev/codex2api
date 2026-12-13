package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"codex-gateway/internal/oauth"
	"codex-gateway/internal/token"
)

const (
	defaultAdminModelsURL = "https://chatgpt.com/backend-api/codex/models"
	maxModelsBody         = 4 << 20
)

type liveModelItem struct {
	ID              string   `json:"id"`
	DisplayName     string   `json:"display_name,omitempty"`
	Description     string   `json:"description,omitempty"`
	Visibility      string   `json:"visibility,omitempty"`
	ContextWindow   int      `json:"context_window,omitempty"`
	InputModalities []string `json:"input_modalities,omitempty"`
	ReasoningLevels []string `json:"reasoning_levels,omitempty"`
	DefaultEffort   string   `json:"default_effort,omitempty"`
	FastSupported   bool     `json:"fast_supported"`
}

func (s *Server) modelsHTTPClient() *http.Client {
	if s.ModelsClient != nil {
		return s.ModelsClient
	}
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (s *Server) modelsURL() string {
	if strings.TrimSpace(s.ModelsURL) != "" {
		return s.ModelsURL
	}
	return defaultAdminModelsURL
}

func (s *Server) liveModels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	version := oauth.ClientVersion()
	access, acc, err := s.Tokens.AccessToken(ctx)
	if err != nil {
		if errors.Is(err, token.ErrReauth) {
			writeJSON(w, http.StatusOK, map[string]any{
				"connected":      false,
				"client_version": version,
				"error":          "Codex 계정을 다시 로그인해야 실시간 모델 목록을 불러올 수 있습니다.",
				"models":         []liveModelItem{},
			})
			return
		}
		var temporary *token.TemporaryError
		if errors.As(err, &temporary) {
			writeError(w, http.StatusBadGateway, "Codex 토큰을 잠시 갱신하지 못했습니다. 잠시 뒤 다시 시도해 주세요.")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"connected":      false,
			"client_version": version,
			"error":          "Codex 계정을 먼저 연결하면 실시간 모델 목록을 조회할 수 있습니다.",
			"models":         []liveModelItem{},
		})
		return
	}
	if strings.TrimSpace(acc.AccountID) == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"connected":      false,
			"client_version": version,
			"error":          "계정 정보에 chatgpt_account_id가 없습니다. 다시 로그인해 주세요.",
			"models":         []liveModelItem{},
		})
		return
	}

	models, err := s.fetchLiveModels(ctx, access, acc.AccountID, version)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"connected":      true,
		"client_version": version,
		"fetched_at":     time.Now().UTC().Format(time.RFC3339),
		"models":         models,
	})
}

func (s *Server) fetchLiveModels(ctx context.Context, access, accountID, version string) ([]liveModelItem, error) {
	u, err := url.Parse(s.modelsURL())
	if err != nil {
		return nil, errors.New("업스트림 모델 주소가 올바르지 않습니다.")
	}
	q := u.Query()
	q.Set("client_version", version)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("모델 목록 요청을 만들지 못했습니다.")
	}
	req.Host = "chatgpt.com"
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("chatgpt-account-id", accountID)
	req.Header.Set("User-Agent", oauth.ClientUserAgent())
	req.Header.Set("originator", oauth.Originator)
	req.Header.Set("version", version)
	req.Header.Set("Accept", "application/json")

	resp, err := s.modelsHTTPClient().Do(req)
	if err != nil {
		return nil, errors.New("업스트림에서 모델 목록을 가져오지 못했습니다.")
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsBody+1))
	if err != nil {
		return nil, errors.New("업스트림 모델 응답을 읽지 못했습니다.")
	}
	if len(body) > maxModelsBody {
		return nil, errors.New("업스트림 모델 응답 크기가 너무 큽니다.")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("업스트림 모델 조회가 실패했습니다 (%d).", resp.StatusCode)
	}
	return parseLiveModels(body)
}

func parseLiveModels(body []byte) ([]liveModelItem, error) {
	var manifest struct {
		Models []struct {
			Slug                     string            `json:"slug"`
			ID                       string            `json:"id"`
			DisplayName              string            `json:"display_name"`
			Description              string            `json:"description"`
			Visibility               string            `json:"visibility"`
			ContextWindow            int               `json:"context_window"`
			InputModalities          []json.RawMessage `json:"input_modalities"`
			DefaultReasoningLevel    string            `json:"default_reasoning_level"`
			SupportedReasoningLevels []json.RawMessage `json:"supported_reasoning_levels"`
			ServiceTiers             []json.RawMessage `json:"service_tiers"`
			AdditionalSpeedTiers     []json.RawMessage `json:"additional_speed_tiers"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return nil, errors.New("업스트림 모델 목록 형식을 해석하지 못했습니다.")
	}
	out := make([]liveModelItem, 0, len(manifest.Models))
	for _, raw := range manifest.Models {
		id := strings.TrimSpace(raw.Slug)
		if id == "" {
			id = strings.TrimSpace(raw.ID)
		}
		if id == "" {
			continue
		}
		modalities := parseStringList(raw.InputModalities)
		efforts := parseReasoningEfforts(raw.SupportedReasoningLevels)
		fast := supportsFastTier(raw.ServiceTiers, raw.AdditionalSpeedTiers)
		out = append(out, liveModelItem{
			ID:              id,
			DisplayName:     strings.TrimSpace(raw.DisplayName),
			Description:     strings.TrimSpace(raw.Description),
			Visibility:      strings.TrimSpace(raw.Visibility),
			ContextWindow:   raw.ContextWindow,
			InputModalities: modalities,
			ReasoningLevels: efforts,
			DefaultEffort:   strings.TrimSpace(raw.DefaultReasoningLevel),
			FastSupported:   fast,
		})
	}
	return out, nil
}

func parseStringList(items []json.RawMessage) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		var s string
		if json.Unmarshal(item, &s) == nil {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func parseReasoningEfforts(items []json.RawMessage) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		var s string
		if json.Unmarshal(item, &s) == nil {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
			continue
		}
		var obj struct {
			Effort string `json:"effort"`
		}
		if json.Unmarshal(item, &obj) == nil {
			if e := strings.TrimSpace(obj.Effort); e != "" {
				out = append(out, e)
			}
		}
	}
	return out
}

func supportsFastTier(serviceTiers, speedTiers []json.RawMessage) bool {
	for _, item := range serviceTiers {
		var s string
		if json.Unmarshal(item, &s) == nil {
			if strings.EqualFold(strings.TrimSpace(s), "priority") || strings.EqualFold(strings.TrimSpace(s), "fast") {
				return true
			}
			continue
		}
		var obj struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if json.Unmarshal(item, &obj) == nil {
			if strings.EqualFold(strings.TrimSpace(obj.ID), "priority") || strings.EqualFold(strings.TrimSpace(obj.Name), "fast") {
				return true
			}
		}
	}
	for _, item := range speedTiers {
		var s string
		if json.Unmarshal(item, &s) == nil && strings.EqualFold(strings.TrimSpace(s), "fast") {
			return true
		}
	}
	return false
}
