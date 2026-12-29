package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"codex-gateway/internal/store"
	"codex-gateway/internal/token"
)

const (
	DefaultBaseURL = "https://api.telegram.org"
	maxResponse    = 256 << 10
)

type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

type Update struct {
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message"`
}

type Message struct {
	MessageID int64  `json:"message_id"`
	Date      int64  `json:"date"`
	Chat      Chat   `json:"chat"`
	From      *User  `json:"from"`
	Text      string `json:"text"`
}

type Chat struct {
	ID       int64  `json:"id"`
	Type     string `json:"type"`
	Username string `json:"username"`
}

type User struct {
	ID       int64  `json:"id"`
	IsBot    bool   `json:"is_bot"`
	Username string `json:"username"`
}

type APIError struct {
	Status      int
	Description string
}

func (e *APIError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("텔레그램 API 오류 (%d): %s", e.Status, e.Description)
	}
	return fmt.Sprintf("텔레그램 API 오류 (%d)", e.Status)
}

type Client struct {
	BaseURL string
	HTTP    *http.Client
}

func NewClient(baseURL string) *Client {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		HTTP: &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func ValidateChatID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 64 {
		return errors.New("텔레그램 유저 ID는 숫자 또는 @채널 형식으로 입력해 주세요.")
	}
	if id[0] == '@' {
		if len(id) < 6 || !isASCIIAlpha(id[1]) {
			return errors.New("텔레그램 유저 ID는 숫자 또는 @채널 형식으로 입력해 주세요.")
		}
		for i := 2; i < len(id); i++ {
			c := id[i]
			if !isASCIIAlpha(c) && !isASCIIDigit(c) && c != '_' {
				return errors.New("텔레그램 유저 ID는 숫자 또는 @채널 형식으로 입력해 주세요.")
			}
		}
		return nil
	}
	digits := id
	if digits[0] == '-' {
		digits = digits[1:]
	}
	if len(digits) == 0 || len(digits) > 20 {
		return errors.New("텔레그램 유저 ID는 숫자 또는 @채널 형식으로 입력해 주세요.")
	}
	for i := 0; i < len(digits); i++ {
		if !isASCIIDigit(digits[i]) {
			return errors.New("텔레그램 유저 ID는 숫자 또는 @채널 형식으로 입력해 주세요.")
		}
	}
	return nil
}

func ValidateBotToken(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 256 {
		return errors.New("텔레그램 봇 토큰 형식이 맞지 않습니다.")
	}
	colon := strings.IndexByte(raw, ':')
	if colon <= 0 || colon != strings.LastIndexByte(raw, ':') {
		return errors.New("텔레그램 봇 토큰 형식이 맞지 않습니다.")
	}
	botID := raw[:colon]
	secret := raw[colon+1:]
	if len(botID) > 20 || len(secret) < 20 || len(secret) > 128 {
		return errors.New("텔레그램 봇 토큰 형식이 맞지 않습니다.")
	}
	for i := 0; i < len(botID); i++ {
		if !isASCIIDigit(botID[i]) {
			return errors.New("텔레그램 봇 토큰 형식이 맞지 않습니다.")
		}
	}
	for i := 0; i < len(secret); i++ {
		c := secret[i]
		if !isASCIIAlpha(c) && !isASCIIDigit(c) && c != '_' && c != '-' {
			return errors.New("텔레그램 봇 토큰 형식이 맞지 않습니다.")
		}
	}
	return nil
}

func (c *Client) Send(ctx context.Context, cfg store.TelegramConfig, text string) error {
	return c.sendMessage(ctx, cfg, text, false)
}

func (c *Client) SendNoPreview(ctx context.Context, cfg store.TelegramConfig, text string) error {
	return c.sendMessage(ctx, cfg, text, true)
}

func (c *Client) sendMessage(ctx context.Context, cfg store.TelegramConfig, text string, noPreview bool) error {
	chatID := strings.TrimSpace(cfg.ChatID)
	botToken := strings.TrimSpace(cfg.BotToken)
	if err := ValidateChatID(chatID); err != nil {
		return err
	}
	if err := ValidateBotToken(botToken); err != nil {
		return err
	}
	if noPreview {
		return c.call(ctx, botToken, "sendMessage", map[string]any{
			"chat_id":              chatID,
			"text":                 text,
			"link_preview_options": map[string]bool{"is_disabled": true},
		}, nil, c.httpClient())
	}
	return c.call(ctx, botToken, "sendMessage", map[string]string{
		"chat_id": chatID,
		"text":    text,
	}, nil, c.httpClient())
}

func (c *Client) SendTest(ctx context.Context, cfg store.TelegramConfig) error {
	return c.Send(ctx, cfg, "[codex-gateway] 텔레그램 알림 연결을 확인했습니다.")
}

func (c *Client) SetMyCommands(ctx context.Context, botToken string, commands []BotCommand) error {
	botToken = strings.TrimSpace(botToken)
	if err := ValidateBotToken(botToken); err != nil {
		return err
	}
	return c.call(ctx, botToken, "setMyCommands", map[string]any{
		"commands": commands,
	}, nil, c.httpClient())
}

func (c *Client) GetUpdates(ctx context.Context, botToken string, offset int64, timeoutSec int) ([]Update, error) {
	botToken = strings.TrimSpace(botToken)
	if err := ValidateBotToken(botToken); err != nil {
		return nil, err
	}
	if timeoutSec < 0 {
		timeoutSec = 0
	}
	var updates []Update
	client := c.pollClient(timeoutSec)
	err := c.call(ctx, botToken, "getUpdates", map[string]any{
		"offset":          offset,
		"timeout":         timeoutSec,
		"allowed_updates": []string{"message"},
	}, &updates, client)
	if err != nil {
		return nil, err
	}
	return updates, nil
}

func (c *Client) call(ctx context.Context, botToken, method string, body any, result any, httpClient *http.Client) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	endpoint := base + "/bot" + botToken + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return sanitizeError("텔레그램 요청을 만들지 못했습니다", err, botToken)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return sanitizeError("텔레그램 서버에 연결하지 못했습니다", err, botToken)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return sanitizeError("텔레그램 응답을 읽지 못했습니다", err, botToken)
	}
	var out struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !out.OK {
		desc := strings.TrimSpace(scrub(out.Description, botToken))
		if len(desc) > 200 {
			desc = desc[:200]
		}
		return &APIError{Status: resp.StatusCode, Description: desc}
	}
	if result != nil && len(out.Result) > 0 {
		if err := json.Unmarshal(out.Result, result); err != nil {
			return sanitizeError("텔레그램 응답을 해석하지 못했습니다", err, botToken)
		}
	}
	return nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *Client) pollClient(timeoutSec int) *http.Client {
	minTimeout := time.Duration(timeoutSec+15) * time.Second
	if c.HTTP != nil {
		if timeoutSec == 0 || c.HTTP.Timeout == 0 || c.HTTP.Timeout >= minTimeout {
			return c.HTTP
		}
		cp := *c.HTTP
		cp.Timeout = minTimeout
		return &cp
	}
	return &http.Client{
		Timeout: minTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type Notifier struct {
	Store  *store.Store
	Client *Client
	Log    *slog.Logger
}

func (n *Notifier) NotifyAutoRefresh(ctx context.Context, event token.AutoRefreshEvent) {
	if n == nil || n.Store == nil {
		return
	}
	cfg, err := n.Store.LoadTelegram(ctx)
	if err != nil {
		n.logger().Warn("load telegram settings failed", "err", err)
		return
	}
	if strings.TrimSpace(cfg.ChatID) == "" || strings.TrimSpace(cfg.BotToken) == "" {
		return
	}
	msg := FormatAutoRefreshMessage(event)
	if msg == "" {
		return
	}
	if err := n.client().Send(ctx, cfg, msg); err != nil {
		n.logger().Warn("telegram notification failed", "kind", string(event.Kind), "err", err)
	}
}

func FormatAutoRefreshMessage(event token.AutoRefreshEvent) string {
	var lines []string
	switch event.Kind {
	case token.AutoRefreshRefreshed:
		lines = append(lines, "[codex-gateway] Codex 토큰 자동 연장 완료")
		if email := strings.TrimSpace(event.Email); email != "" {
			lines = append(lines, "계정: "+email)
		}
		if !event.ExpiresAt.IsZero() {
			lines = append(lines, "새 만료 시각: "+formatLocalTime(event.ExpiresAt))
		}
	case token.AutoRefreshFailed:
		lines = append(lines, "[codex-gateway] Codex 토큰 자동 연장 실패")
		if email := strings.TrimSpace(event.Email); email != "" {
			lines = append(lines, "계정: "+email)
		}
		if event.Err != nil {
			lines = append(lines, "원인: "+sanitizeInline(event.Err.Error(), 200))
		}
		if event.RetryIn > 0 {
			lines = append(lines, "다음 재시도: "+formatRetryDelay(event.RetryIn)+" 후")
		}
		if !event.ExpiresAt.IsZero() {
			lines = append(lines, "현재 만료 시각: "+formatLocalTime(event.ExpiresAt))
		}
	case token.AutoRefreshReauthRequired:
		lines = append(lines, "[codex-gateway] Codex 재로그인 필요")
		if email := strings.TrimSpace(event.Email); email != "" {
			lines = append(lines, "계정: "+email)
		}
		lines = append(lines, "토큰 자동 연장이 중단되었습니다. /login 으로 바로 다시 로그인하거나, 관리 화면 또는 codex-gateway auth login 을 이용해 주세요.")
	default:
		return ""
	}
	return strings.Join(lines, "\n")
}

func (n *Notifier) client() *Client {
	if n.Client != nil {
		return n.Client
	}
	return NewClient("")
}

func (n *Notifier) logger() *slog.Logger {
	if n.Log != nil {
		return n.Log
	}
	return slog.Default()
}

func formatLocalTime(t time.Time) string {
	return t.Local().Format("2006-01-02 15:04:05 MST")
}

func formatRetryDelay(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Second {
		return "1초"
	}
	if d < time.Minute {
		return fmt.Sprintf("%d초", int(d/time.Second))
	}
	if d < time.Hour {
		mins := int(d / time.Minute)
		secs := int((d % time.Minute) / time.Second)
		if secs == 0 {
			return fmt.Sprintf("%d분", mins)
		}
		return fmt.Sprintf("%d분 %d초", mins, secs)
	}
	hours := int(d / time.Hour)
	mins := int((d % time.Hour) / time.Minute)
	if mins == 0 {
		return fmt.Sprintf("%d시간", hours)
	}
	return fmt.Sprintf("%d시간 %d분", hours, mins)
}

func sanitizeError(prefix string, err error, secret string) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	msg := scrub(err.Error(), secret)
	if msg == "" {
		return errors.New(prefix)
	}
	return fmt.Errorf("%s: %s", prefix, msg)
}

func scrub(text, secret string) string {
	if secret == "" {
		return text
	}
	text = strings.ReplaceAll(text, secret, "[redacted]")
	text = strings.ReplaceAll(text, url.PathEscape(secret), "[redacted]")
	text = strings.ReplaceAll(text, url.QueryEscape(secret), "[redacted]")
	if colon := strings.IndexByte(secret, ':'); colon >= 0 {
		if part := secret[colon+1:]; len(part) >= 12 {
			text = strings.ReplaceAll(text, part, "[redacted]")
			text = strings.ReplaceAll(text, url.PathEscape(part), "[redacted]")
		}
	}
	return text
}

func sanitizeInline(text string, limit int) string {
	text = strings.NewReplacer("\r", " ", "\n", " ").Replace(strings.TrimSpace(text))
	if limit > 0 && len(text) > limit {
		return text[:limit]
	}
	return text
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}
