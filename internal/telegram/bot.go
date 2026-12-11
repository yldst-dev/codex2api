package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"codex-gateway/internal/apikey"
	"codex-gateway/internal/oauth"
	"codex-gateway/internal/store"
	"codex-gateway/internal/token"
	"codex-gateway/internal/update"
)

const (
	defaultPollTimeout   = 25
	defaultIdleInterval  = 15 * time.Second
	defaultRetryInitial  = 2 * time.Second
	defaultRetryMax      = time.Minute
	defaultMaxMessageAge = 2 * time.Minute
	maxListedKeys        = 30
)

func DefaultCommands() []BotCommand {
	return []BotCommand{
		{Command: "status", Description: "게이트웨이와 Codex 토큰 상태 보기"},
		{Command: "refresh", Description: "Codex 토큰 지금 바로 연장하기"},
		{Command: "keys", Description: "발급된 API 키 목록 보기"},
		{Command: "update", Description: "최신 버전 확인하기"},
		{Command: "help", Description: "사용 가능한 명령어 보기"},
	}
}

type Bot struct {
	Store       *store.Store
	Client      *Client
	Tokens      *token.Manager
	Keys        *apikey.Service
	Updates     *update.Client
	GatewayAddr func() string
	Version     string
	Log         *slog.Logger

	mu            sync.Mutex
	wakeup        chan struct{}
	cancelPoll    context.CancelFunc
	pollTimeout   int
	idleInterval  time.Duration
	retryInitial  time.Duration
	retryMax      time.Duration
	maxMessageAge time.Duration
	clock         func() time.Time
}

func (b *Bot) NotifyConfigChanged() {
	b.mu.Lock()
	cancel := b.cancelPoll
	ch := b.ensureWakeupLocked()
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (b *Bot) Run(ctx context.Context) {
	if b == nil || b.Store == nil {
		return
	}
	b.mu.Lock()
	wakeup := b.ensureWakeupLocked()
	b.mu.Unlock()

	var registeredToken string
	var offset int64
	var retryDelay time.Duration

	for {
		if ctx.Err() != nil {
			return
		}
		cfg, err := b.Store.LoadTelegram(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			retryDelay = b.nextRetry(retryDelay)
			b.logger().Warn("telegram bot load settings failed", "err", err)
			if !waitInterruptible(ctx, wakeup, retryDelay) {
				return
			}
			continue
		}
		chatID := strings.TrimSpace(cfg.ChatID)
		botToken := strings.TrimSpace(cfg.BotToken)
		if chatID == "" || botToken == "" {
			registeredToken = ""
			offset = 0
			retryDelay = 0
			if !waitInterruptible(ctx, wakeup, b.idleWait()) {
				return
			}
			continue
		}

		if registeredToken != botToken {
			offset = 0
			syncCtx, cancelSync := context.WithTimeout(ctx, 15*time.Second)
			err := b.client().SetMyCommands(syncCtx, botToken, DefaultCommands())
			cancelSync()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				wait := b.errorBackoff(err, &retryDelay)
				b.logger().Warn("telegram bot command registration failed", "err", err)
				if !waitInterruptible(ctx, wakeup, wait) {
					return
				}
				continue
			}
			registeredToken = botToken
			retryDelay = 0
			b.logger().Info("telegram bot commands registered", "count", len(DefaultCommands()))
		}

		pollCtx, cancelPoll := context.WithCancel(ctx)
		b.setCancelPoll(cancelPoll)
		updates, err := b.client().GetUpdates(pollCtx, botToken, offset, b.pollSeconds())
		b.clearCancelPoll(cancelPoll)
		cancelPoll()

		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if pollCtx.Err() != nil {
				retryDelay = 0
				continue
			}
			wait := b.errorBackoff(err, &retryDelay)
			b.logger().Warn("telegram bot poll failed", "err", err)
			if !waitInterruptible(ctx, wakeup, wait) {
				return
			}
			continue
		}

		retryDelay = 0
		for _, upd := range updates {
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
			if ctx.Err() != nil {
				return
			}
			b.handleMessage(ctx, cfg, upd.Message)
		}
	}
}

func (b *Bot) handleMessage(ctx context.Context, cfg store.TelegramConfig, msg *Message) {
	if !isAuthorized(msg, cfg.ChatID) {
		return
	}
	if msg.Date > 0 && b.now().Sub(time.Unix(msg.Date, 0)) > b.messageMaxAge() {
		return
	}
	cmd, ok := parseCommand(msg.Text)
	if !ok {
		return
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	reply := b.execute(cmdCtx, cmd)
	if reply == "" || ctx.Err() != nil {
		return
	}
	sendCtx, cancelSend := context.WithTimeout(ctx, 15*time.Second)
	defer cancelSend()
	if err := b.client().Send(sendCtx, cfg, reply); err != nil {
		b.logger().Warn("telegram bot reply failed", "command", cmd, "err", err)
	}
}

func (b *Bot) execute(ctx context.Context, cmd string) string {
	switch cmd {
	case "start", "help":
		return b.helpText()
	case "status":
		return b.statusText(ctx)
	case "refresh":
		return b.refreshText(ctx)
	case "keys":
		return b.keysText(ctx)
	case "update":
		return b.updateText(ctx)
	default:
		return "[codex-gateway] 알 수 없는 명령어입니다. /help 로 사용 가능한 명령어를 확인해 주세요."
	}
}

func (b *Bot) helpText() string {
	lines := []string{"[codex-gateway] 사용 가능한 명령어"}
	for _, item := range DefaultCommands() {
		lines = append(lines, fmt.Sprintf("/%s - %s", item.Command, item.Description))
	}
	return strings.Join(lines, "\n")
}

func (b *Bot) statusText(ctx context.Context) string {
	lines := []string{"[codex-gateway] 상태"}
	if b.GatewayAddr != nil {
		if addr := strings.TrimSpace(b.GatewayAddr()); addr != "" {
			lines = append(lines, "게이트웨이: 실행 중 ("+addr+")")
		} else {
			lines = append(lines, "게이트웨이: 멈춤")
		}
	}
	if b.Tokens != nil {
		acc, err := b.Tokens.Account(ctx)
		if err != nil {
			lines = append(lines, "Codex 상태: 확인 실패")
		} else if acc == nil {
			lines = append(lines, "Codex 상태: 연결 안 됨")
		} else {
			state := "정상"
			if acc.Status == store.OAuthReauth {
				state = "재로그인 필요"
			} else if acc.Status != store.OAuthActive {
				state = acc.Status
			}
			lines = append(lines, "Codex 상태: "+state)
			if email := strings.TrimSpace(acc.Email); email != "" {
				lines = append(lines, "계정: "+email)
			}
			if plan := strings.TrimSpace(acc.PlanType); plan != "" {
				lines = append(lines, "플랜: "+plan)
			}
			if !acc.ExpiresAt.IsZero() {
				lines = append(lines, "토큰 만료: "+formatLocalTime(acc.ExpiresAt))
			}
			if next := b.Tokens.NextAutoRefresh(acc); !next.IsZero() {
				lines = append(lines, "다음 자동 연장: "+formatLocalTime(next))
			}
		}
	}
	if b.Keys != nil {
		if keys, err := b.Keys.List(ctx); err == nil {
			active := 0
			for _, k := range keys {
				if k.Status == store.KeyActive {
					active++
				}
			}
			lines = append(lines, fmt.Sprintf("API 키: 사용 중 %d개 / 전체 %d개", active, len(keys)))
		}
	}
	ver := strings.TrimSpace(b.Version)
	if ver == "" {
		ver = "dev"
	}
	lines = append(lines, fmt.Sprintf("버전: %s (Codex %s)", ver, oauth.ClientVersion()))
	return strings.Join(lines, "\n")
}

func (b *Bot) refreshText(ctx context.Context) string {
	if b.Tokens == nil {
		return "[codex-gateway] 토큰 관리자가 준비되지 않았습니다."
	}
	acc, err := b.Tokens.ForceRefresh(ctx)
	if err != nil {
		if errors.Is(err, token.ErrReauth) {
			return "[codex-gateway] Codex 재로그인 필요\n저장된 세션이 만료되었습니다. 관리 화면이나 codex-gateway auth login 으로 다시 로그인해 주세요."
		}
		return "[codex-gateway] Codex 토큰 연장 실패\n원인: " + sanitizeInline(err.Error(), 200)
	}
	lines := []string{"[codex-gateway] Codex 토큰 연장 완료"}
	if email := strings.TrimSpace(acc.Email); email != "" {
		lines = append(lines, "계정: "+email)
	}
	if !acc.ExpiresAt.IsZero() {
		lines = append(lines, "새 만료 시각: "+formatLocalTime(acc.ExpiresAt))
	}
	return strings.Join(lines, "\n")
}

func (b *Bot) keysText(ctx context.Context) string {
	if b.Keys == nil {
		return "[codex-gateway] API 키 서비스가 준비되지 않았습니다."
	}
	keys, err := b.Keys.List(ctx)
	if err != nil {
		return "[codex-gateway] API 키 목록을 불러오지 못했습니다."
	}
	if len(keys) == 0 {
		return "[codex-gateway] 발급된 API 키가 없습니다."
	}
	active := 0
	for _, k := range keys {
		if k.Status == store.KeyActive {
			active++
		}
	}
	lines := []string{fmt.Sprintf("[codex-gateway] API 키 목록 (사용 중 %d개 / 전체 %d개)", active, len(keys))}
	limit := len(keys)
	if limit > maxListedKeys {
		limit = maxListedKeys
	}
	for i := 0; i < limit; i++ {
		k := keys[i]
		status := "폐기됨"
		if k.Status == store.KeyActive {
			status = "사용 중"
		}
		last := "사용 기록 없음"
		if k.LastUsedAt != nil {
			last = formatLocalTime(*k.LastUsedAt)
		}
		lines = append(lines, fmt.Sprintf("- %s (%s) | %s | %s", k.Name, k.Prefix, status, last))
	}
	if len(keys) > limit {
		lines = append(lines, fmt.Sprintf("외 %d개 더 있습니다.", len(keys)-limit))
	}
	return strings.Join(lines, "\n")
}

func (b *Bot) updateText(ctx context.Context) string {
	if b.Updates == nil {
		return "[codex-gateway] 업데이트 확인 기능이 비활성화되어 있습니다."
	}
	current := strings.TrimSpace(b.Version)
	if current == "" {
		current = "dev"
	}
	rel, err := b.Updates.Latest(ctx)
	if err != nil {
		if errors.Is(err, update.ErrNoRelease) {
			return "[codex-gateway] 게시된 릴리스가 없습니다."
		}
		return "[codex-gateway] 최신 버전을 확인하지 못했습니다.\n원인: " + sanitizeInline(err.Error(), 200)
	}
	if !update.ValidTag(current) {
		return fmt.Sprintf("[codex-gateway] 버전 확인\n현재 버전: %s (개발 빌드)\n최신 버전: %s", current, rel.Tag)
	}
	if update.Newer(rel.Tag, current) {
		return fmt.Sprintf("[codex-gateway] 새 버전이 있습니다\n현재 버전: %s\n최신 버전: %s\n관리 화면 업데이트 탭이나 codex-gateway update 로 업데이트할 수 있습니다.", current, rel.Tag)
	}
	return fmt.Sprintf("[codex-gateway] 최신 버전을 쓰고 있습니다\n현재 버전: %s", current)
}

func parseCommand(text string) (string, bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return "", false
	}
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return "", false
	}
	tokenPart := strings.TrimPrefix(fields[0], "/")
	if at := strings.IndexByte(tokenPart, '@'); at >= 0 {
		tokenPart = tokenPart[:at]
	}
	cmd := strings.ToLower(strings.TrimSpace(tokenPart))
	if cmd == "" {
		return "", false
	}
	return cmd, true
}

func isAuthorized(msg *Message, configuredChatID string) bool {
	if msg == nil {
		return false
	}
	configuredChatID = strings.TrimSpace(configuredChatID)
	if configuredChatID == "" {
		return false
	}
	if msg.From != nil && msg.From.IsBot {
		return false
	}
	if configuredChatID[0] == '@' {
		return msg.Chat.Username != "" && strings.EqualFold("@"+msg.Chat.Username, configuredChatID)
	}
	wantID, err := strconv.ParseInt(configuredChatID, 10, 64)
	if err != nil {
		return false
	}
	if msg.Chat.ID != wantID {
		return false
	}
	if wantID > 0 {
		return msg.From != nil && msg.From.ID == wantID
	}
	return true
}

func (b *Bot) ensureWakeupLocked() chan struct{} {
	if b.wakeup == nil {
		b.wakeup = make(chan struct{}, 1)
	}
	return b.wakeup
}

func (b *Bot) setCancelPoll(cancel context.CancelFunc) {
	b.mu.Lock()
	b.cancelPoll = cancel
	b.mu.Unlock()
}

func (b *Bot) clearCancelPoll(cancel context.CancelFunc) {
	b.mu.Lock()
	b.cancelPoll = nil
	b.mu.Unlock()
}

func (b *Bot) errorBackoff(err error, retryDelay *time.Duration) time.Duration {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
		*retryDelay = b.maxRetry()
		return b.maxRetry()
	}
	*retryDelay = b.nextRetry(*retryDelay)
	return *retryDelay
}

func (b *Bot) nextRetry(prev time.Duration) time.Duration {
	initial := b.initialRetry()
	maxDelay := b.maxRetry()
	if prev <= 0 {
		return initial
	}
	next := prev * 2
	if next > maxDelay {
		return maxDelay
	}
	return next
}

func (b *Bot) client() *Client {
	if b.Client != nil {
		return b.Client
	}
	return NewClient("")
}

func (b *Bot) logger() *slog.Logger {
	if b.Log != nil {
		return b.Log
	}
	return slog.Default()
}

func (b *Bot) pollSeconds() int {
	if b.pollTimeout > 0 {
		return b.pollTimeout
	}
	return defaultPollTimeout
}

func (b *Bot) idleWait() time.Duration {
	if b.idleInterval > 0 {
		return b.idleInterval
	}
	return defaultIdleInterval
}

func (b *Bot) initialRetry() time.Duration {
	if b.retryInitial > 0 {
		return b.retryInitial
	}
	return defaultRetryInitial
}

func (b *Bot) maxRetry() time.Duration {
	if b.retryMax > 0 {
		return b.retryMax
	}
	return defaultRetryMax
}

func (b *Bot) messageMaxAge() time.Duration {
	if b.maxMessageAge > 0 {
		return b.maxMessageAge
	}
	return defaultMaxMessageAge
}

func (b *Bot) now() time.Time {
	if b.clock != nil {
		return b.clock()
	}
	return time.Now()
}

func waitInterruptible(ctx context.Context, wakeup <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wakeup:
		return ctx.Err() == nil
	case <-timer.C:
		return ctx.Err() == nil
	}
}
