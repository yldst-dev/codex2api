package telegram

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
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
	defaultLoginTTL      = 10 * time.Minute
	maxListedKeys        = 30
)

var (
	ErrUpdateDisabled    = errors.New("update disabled")
	ErrUpdateDevBuild    = errors.New("development build")
	ErrUpdateUnsupported = errors.New("update unsupported")
	ErrUpdateBusy        = errors.New("update busy")
	ErrAlreadyLatest     = errors.New("already latest")
)

type UpdateApplyResult struct {
	Current string
	Target  string
	Mode    string
}

type UpdateApplier interface {
	CanApplyUpdate() bool
	ApplyUpdate(ctx context.Context, onDone func(target string, err error)) (UpdateApplyResult, error)
}

func DefaultCommands() []BotCommand {
	return []BotCommand{
		{Command: "status", Description: "게이트웨이와 Codex 토큰 상태 보기"},
		{Command: "refresh", Description: "Codex 토큰 지금 바로 연장하기"},
		{Command: "login", Description: "Codex 계정 로그인 또는 재로그인하기"},
		{Command: "keys", Description: "발급된 API 키 목록 보기"},
		{Command: "update", Description: "최신 버전 확인 및 업데이트 적용하기"},
		{Command: "help", Description: "사용 가능한 명령어 보기"},
	}
}

type Bot struct {
	Store       *store.Store
	Client      *Client
	Tokens      *token.Manager
	OAuth       *oauth.Client
	Keys        *apikey.Service
	Updates     *update.Client
	Updater     UpdateApplier
	GatewayAddr func() string
	Version     string
	Log         *slog.Logger

	mu             sync.Mutex
	wakeup         chan struct{}
	cancelPoll     context.CancelFunc
	login          *pendingLogin
	pollTimeout    int
	idleInterval   time.Duration
	retryInitial   time.Duration
	retryMax       time.Duration
	maxMessageAge  time.Duration
	loginTTL       time.Duration
	clock          func() time.Time
	listenCallback func() (net.Listener, error)
}

type pendingLogin struct {
	flow      *oauth.Flow
	expires   time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	mu        sync.Mutex
	completed bool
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
	defer b.cancelLogin()
	b.mu.Lock()
	wakeup := b.ensureWakeupLocked()
	b.mu.Unlock()

	var registeredToken string
	var registeredChatID string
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
			b.cancelLogin()
			registeredToken = ""
			registeredChatID = ""
			offset = 0
			retryDelay = 0
			if !waitInterruptible(ctx, wakeup, b.idleWait()) {
				return
			}
			continue
		}
		if registeredChatID != "" && registeredChatID != chatID {
			b.cancelLogin()
		}
		registeredChatID = chatID

		if registeredToken != botToken {
			b.cancelLogin()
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
	cmd, args, ok := parseCommand(msg.Text)
	var reply string
	var noPreview bool
	if ok {
		cmdCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		defer cancel()
		reply, noPreview = b.execute(ctx, cmdCtx, cfg, cmd, args)
	} else if b.shouldHandleCallback(msg.Text) {
		cmdCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		defer cancel()
		reply = b.completeLogin(cmdCtx, msg.Text)
	} else {
		return
	}
	if reply == "" || ctx.Err() != nil {
		return
	}
	sendCtx, cancelSend := context.WithTimeout(ctx, 15*time.Second)
	defer cancelSend()
	var err error
	if noPreview {
		err = b.client().SendNoPreview(sendCtx, cfg, reply)
	} else {
		err = b.client().Send(sendCtx, cfg, reply)
	}
	if err != nil {
		label := cmd
		if label == "" {
			label = "login-callback"
		}
		b.logger().Warn("telegram bot reply failed", "command", label, "err", err)
	}
}

func (b *Bot) execute(runCtx, cmdCtx context.Context, cfg store.TelegramConfig, cmd, args string) (string, bool) {
	switch cmd {
	case "start", "help":
		return b.helpText(), false
	case "status":
		return b.statusText(cmdCtx), false
	case "refresh":
		return b.refreshText(cmdCtx), false
	case "login":
		return b.loginText(runCtx, cmdCtx, cfg, args)
	case "keys":
		return b.keysText(cmdCtx), false
	case "update":
		return b.updateCommandText(runCtx, cmdCtx, cfg, args), false
	case "update_apply":
		return b.updateApplyText(runCtx, cmdCtx, cfg), false
	default:
		return "[codex-gateway] 알 수 없는 명령어입니다. /help 로 사용 가능한 명령어를 확인해 주세요.", false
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
			lines = append(lines, "Codex 상태: 연결 안 됨 (/login 으로 로그인)")
		} else {
			state := "정상"
			if acc.Status == store.OAuthReauth {
				state = "재로그인 필요 (/login 으로 로그인)"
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
			return "[codex-gateway] Codex 재로그인 필요\n저장된 세션이 만료되었습니다. /login 으로 바로 다시 로그인하거나, 관리 화면 또는 codex-gateway auth login 을 이용해 주세요."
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

func (b *Bot) updateCommandText(runCtx, cmdCtx context.Context, cfg store.TelegramConfig, args string) string {
	switch strings.ToLower(strings.TrimSpace(args)) {
	case "", "check", "확인":
		return b.updateText(cmdCtx)
	case "apply", "now", "install", "적용", "실행":
		return b.updateApplyText(runCtx, cmdCtx, cfg)
	default:
		return "[codex-gateway] 사용법: /update (버전 확인) 또는 /update apply (업데이트 적용)"
	}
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
		if b.Updater != nil && b.Updater.CanApplyUpdate() {
			return fmt.Sprintf("[codex-gateway] 새 버전이 있습니다\n현재 버전: %s\n최신 버전: %s\n바로 업데이트하려면 /update apply (또는 /update_apply)를 입력해 주세요.", current, rel.Tag)
		}
		return fmt.Sprintf("[codex-gateway] 새 버전이 있습니다\n현재 버전: %s\n최신 버전: %s\n관리 화면 업데이트 탭이나 codex-gateway update 로 업데이트할 수 있습니다.", current, rel.Tag)
	}
	return fmt.Sprintf("[codex-gateway] 최신 버전을 쓰고 있습니다\n현재 버전: %s", current)
}

func (b *Bot) updateApplyText(runCtx, cmdCtx context.Context, cfg store.TelegramConfig) string {
	if b.Updater == nil {
		return "[codex-gateway] 이 설치 환경에서는 봇에서 자동 업데이트할 수 없습니다. 관리 화면이나 codex-gateway update 를 이용해 주세요."
	}
	onDone := func(target string, err error) {
		if err != nil {
			b.sendAsync(runCtx, cfg, "update-apply", fmt.Sprintf("[codex-gateway] 업데이트 설치 실패\n대상 버전: %s\n원인: %s", target, sanitizeInline(err.Error(), 200)))
			return
		}
		b.sendAsync(runCtx, cfg, "update-apply", fmt.Sprintf("[codex-gateway] 업데이트 설치 완료\n새 버전 %s 로 게이트웨이를 재시작합니다. 잠시 뒤 /status 로 확인해 주세요.", target))
	}
	res, err := b.Updater.ApplyUpdate(cmdCtx, onDone)
	if err != nil {
		switch {
		case errors.Is(err, ErrUpdateDisabled):
			return "[codex-gateway] 업데이트 기능이 비활성화되어 있습니다."
		case errors.Is(err, ErrUpdateDevBuild):
			ver := strings.TrimSpace(res.Current)
			if ver == "" {
				ver = "dev"
			}
			return fmt.Sprintf("[codex-gateway] 개발 빌드(%s)는 자동 업데이트할 수 없습니다.", ver)
		case errors.Is(err, ErrUpdateUnsupported):
			return "[codex-gateway] 이 설치 환경에서는 봇에서 자동 업데이트할 수 없습니다. 설치 스크립트나 codex-gateway update 를 이용해 주세요."
		case errors.Is(err, ErrUpdateBusy):
			return "[codex-gateway] 업데이트가 이미 진행 중입니다. 잠시 뒤 /status 로 버전을 확인해 주세요."
		case errors.Is(err, ErrAlreadyLatest):
			ver := strings.TrimSpace(res.Current)
			if ver == "" {
				ver = strings.TrimSpace(b.Version)
			}
			return fmt.Sprintf("[codex-gateway] 이미 최신 버전을 쓰고 있습니다\n현재 버전: %s", ver)
		case errors.Is(err, update.ErrNoRelease):
			return "[codex-gateway] 게시된 릴리스가 없습니다."
		default:
			return "[codex-gateway] 업데이트를 시작하지 못했습니다.\n원인: " + sanitizeInline(err.Error(), 200)
		}
	}
	if res.Mode == "systemd" {
		return fmt.Sprintf("[codex-gateway] 업데이트를 요청했습니다\n현재 버전: %s\n대상 버전: %s\n업데이트 도우미(systemd)가 설치 후 서비스를 자동으로 재시작합니다. 잠시 뒤 /status 로 버전을 확인해 주세요.", res.Current, res.Target)
	}
	return fmt.Sprintf("[codex-gateway] 업데이트를 시작합니다\n현재 버전: %s\n대상 버전: %s\n설치가 끝나면 게이트웨이가 자동으로 재시작됩니다.", res.Current, res.Target)
}

func (b *Bot) loginText(runCtx, cmdCtx context.Context, cfg store.TelegramConfig, args string) (string, bool) {
	if b.Tokens == nil {
		return "[codex-gateway] 토큰 관리자가 준비되지 않았습니다.", false
	}
	arg := strings.TrimSpace(args)
	switch strings.ToLower(arg) {
	case "":
		return b.startLogin(runCtx, cfg), true
	case "cancel", "취소":
		if b.cancelLogin() {
			return "[codex-gateway] 진행 중인 Codex 로그인을 취소했습니다.", false
		}
		return "[codex-gateway] 진행 중인 Codex 로그인이 없습니다.", false
	default:
		return b.completeLogin(cmdCtx, arg), false
	}
}

func (b *Bot) startLogin(runCtx context.Context, cfg store.TelegramConfig) string {
	flow, authURL, err := oauth.StartFlow(b.OAuth)
	if err != nil {
		b.logger().Warn("telegram bot oauth start failed", "err", err)
		return "[codex-gateway] Codex 로그인을 시작하지 못했습니다. 잠시 뒤 다시 시도해 주세요."
	}
	b.cancelLogin()
	ttl := b.loginTimeout()
	loginCtx, cancel := context.WithTimeout(runCtx, ttl)
	p := &pendingLogin{
		flow:    flow,
		expires: b.now().Add(ttl),
		ctx:     loginCtx,
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	ln, lnErr := b.callbackListener()()
	autoCallback := lnErr == nil
	if lnErr != nil {
		b.logger().Warn("telegram bot oauth callback listener unavailable", "err", lnErr)
		close(p.done)
	}
	b.mu.Lock()
	b.login = p
	b.mu.Unlock()
	if ln != nil {
		go b.awaitLoginCallback(runCtx, cfg, p, ln)
	}
	lines := []string{
		"[codex-gateway] Codex 로그인 시작",
		"1. 아래 링크를 브라우저에서 열어 OpenAI 계정에 로그인해 주세요.",
		authURL,
		"",
		"2. 로그인 뒤 브라우저가 localhost:1455 로 이동해 연결할 수 없다는 화면이 뜨면, 주소창의 전체 URL을 복사해 이 채팅에 그대로 붙여 넣어 주세요.",
	}
	if autoCallback {
		lines = append(lines, "(서버와 같은 기기이거나 SSH 1455 터널이 열려 있으면 자동으로 완료됩니다.)")
	}
	lines = append(lines,
		"",
		"유효 시각: "+formatLocalTime(p.expires)+" 까지",
		"취소: /login cancel",
	)
	return strings.Join(lines, "\n")
}

func (b *Bot) awaitLoginCallback(runCtx context.Context, cfg store.TelegramConfig, p *pendingLogin, ln net.Listener) {
	defer close(p.done)
	defer p.cancel()
	tok, err := p.flow.ServeCallback(p.ctx, ln)
	if err != nil {
		if p.ctx.Err() != nil {
			if errors.Is(p.ctx.Err(), context.DeadlineExceeded) {
				b.clearLogin(p)
			}
			return
		}
		p.mu.Lock()
		done := p.completed
		p.mu.Unlock()
		if done {
			return
		}
		b.clearLogin(p)
		b.sendAsync(runCtx, cfg, "login-callback", "[codex-gateway] 자동 콜백 로그인에 실패했습니다.\n"+formatLoginError(err)+"\n/login 으로 다시 시도해 주세요.")
		return
	}
	p.mu.Lock()
	if p.completed {
		p.mu.Unlock()
		return
	}
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(runCtx), 15*time.Second)
	acc, err := b.Tokens.SaveLogin(saveCtx, tok)
	cancelSave()
	if err != nil {
		p.mu.Unlock()
		b.sendAsync(runCtx, cfg, "login-callback", "[codex-gateway] Codex 로그인 정보를 저장하지 못했습니다.\n원인: "+sanitizeInline(err.Error(), 200))
		return
	}
	p.completed = true
	p.mu.Unlock()
	b.clearLogin(p)
	b.sendAsync(runCtx, cfg, "login-callback", b.loginSuccessText(acc))
}

func (b *Bot) completeLogin(cmdCtx context.Context, raw string) string {
	if b.Tokens == nil {
		return "[codex-gateway] 토큰 관리자가 준비되지 않았습니다."
	}
	p := b.currentLogin()
	if p == nil {
		return "[codex-gateway] 진행 중인 Codex 로그인이 없거나 만료되었습니다. /login 으로 다시 시작해 주세요."
	}
	_, state, err := oauth.ParseCallback(raw)
	if err != nil {
		return "[codex-gateway] Codex 로그인 실패\n" + formatLoginError(err)
	}
	if subtle.ConstantTimeCompare([]byte(state), []byte(p.flow.State)) != 1 {
		return "[codex-gateway] Codex 로그인 실패\n콜백 주소의 state 값이 현재 진행 중인 로그인과 맞지 않습니다. 가장 최근 /login 링크로 로그인한 전체 주소를 붙여 넣어 주세요."
	}

	p.mu.Lock()
	if p.completed {
		p.mu.Unlock()
		return "[codex-gateway] Codex 로그인이 이미 완료되었습니다. /status 로 상태를 확인해 주세요."
	}
	if p.ctx.Err() != nil || b.now().After(p.expires) {
		p.mu.Unlock()
		b.clearLogin(p)
		return "[codex-gateway] 진행 중인 Codex 로그인이 없거나 만료되었습니다. /login 으로 다시 시작해 주세요."
	}
	exchangeCtx, cancelExchange := context.WithCancel(cmdCtx)
	stopCancel := context.AfterFunc(p.ctx, cancelExchange)
	tok, err := p.flow.ExchangeCallback(exchangeCtx, raw)
	stopCancel()
	cancelExchange()
	if err != nil {
		p.mu.Unlock()
		if p.ctx.Err() != nil {
			return "[codex-gateway] 진행 중인 Codex 로그인이 취소되었거나 만료되었습니다. /login 으로 다시 시작해 주세요."
		}
		return "[codex-gateway] Codex 로그인 실패\n" + formatLoginError(err) + "\n/login 으로 다시 시도해 주세요."
	}
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(cmdCtx), 15*time.Second)
	acc, err := b.Tokens.SaveLogin(saveCtx, tok)
	cancelSave()
	if err != nil {
		p.mu.Unlock()
		return "[codex-gateway] Codex 로그인 정보를 저장하지 못했습니다.\n원인: " + sanitizeInline(err.Error(), 200)
	}
	p.completed = true
	p.mu.Unlock()

	b.finishLogin(p)
	return b.loginSuccessText(acc)
}

func (b *Bot) loginSuccessText(acc *store.OAuthAccount) string {
	lines := []string{"[codex-gateway] Codex 로그인 완료"}
	if acc != nil {
		if email := strings.TrimSpace(acc.Email); email != "" {
			lines = append(lines, "계정: "+email)
		}
		if plan := strings.TrimSpace(acc.PlanType); plan != "" {
			lines = append(lines, "플랜: "+plan)
		}
		if !acc.ExpiresAt.IsZero() {
			lines = append(lines, "토큰 만료: "+formatLocalTime(acc.ExpiresAt))
		}
		if b.Tokens != nil {
			if next := b.Tokens.NextAutoRefresh(acc); !next.IsZero() {
				lines = append(lines, "다음 자동 연장: "+formatLocalTime(next))
			}
		}
		if strings.TrimSpace(acc.AccountID) == "" {
			lines = append(lines, "주의: ChatGPT 계정 ID를 받지 못했습니다. Codex 요청에 문제가 있으면 /login 으로 다시 시도해 주세요.")
		}
	}
	return strings.Join(lines, "\n")
}

func (b *Bot) sendAsync(runCtx context.Context, cfg store.TelegramConfig, label, text string) {
	if text == "" || runCtx.Err() != nil {
		return
	}
	sendCtx, cancel := context.WithTimeout(runCtx, 15*time.Second)
	defer cancel()
	if err := b.client().Send(sendCtx, cfg, text); err != nil {
		b.logger().Warn("telegram bot reply failed", "command", label, "err", err)
	}
}

func (b *Bot) currentLogin() *pendingLogin {
	b.mu.Lock()
	p := b.login
	if p != nil && b.now().After(p.expires) {
		b.login = nil
		b.mu.Unlock()
		p.cancel()
		return nil
	}
	b.mu.Unlock()
	return p
}

func (b *Bot) clearLogin(p *pendingLogin) {
	b.mu.Lock()
	if b.login == p {
		b.login = nil
	}
	b.mu.Unlock()
}

func (b *Bot) finishLogin(p *pendingLogin) {
	b.clearLogin(p)
	p.cancel()
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
	}
}

func (b *Bot) cancelLogin() bool {
	b.mu.Lock()
	p := b.login
	b.login = nil
	b.mu.Unlock()
	if p == nil {
		return false
	}
	active := !b.now().After(p.expires)
	p.cancel()
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
	}
	return active
}

func (b *Bot) shouldHandleCallback(text string) bool {
	raw := strings.TrimSpace(text)
	if raw == "" {
		return false
	}
	if looksLikeCallback(raw) {
		return true
	}
	if b.currentLogin() == nil {
		return false
	}
	lower := strings.ToLower(raw)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func looksLikeCallbackPath(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "/auth/callback")
}

func looksLikeCallback(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return false
	}
	if strings.HasPrefix(lower, "/auth/callback") {
		return true
	}
	if strings.Contains(lower, "localhost:1455/auth/callback") ||
		strings.Contains(lower, "127.0.0.1:1455/auth/callback") ||
		strings.Contains(lower, "[::1]:1455/auth/callback") {
		return true
	}
	if strings.HasPrefix(lower, "http://localhost:1455") ||
		strings.HasPrefix(lower, "https://localhost:1455") ||
		strings.HasPrefix(lower, "http://127.0.0.1:1455") ||
		strings.HasPrefix(lower, "https://127.0.0.1:1455") {
		return true
	}
	return strings.Contains(lower, "code=") && strings.Contains(lower, "state=")
}

func formatLoginError(err error) string {
	msg := err.Error()
	switch {
	case msg == "callback URL is empty":
		return "콜백 주소가 비어 있습니다. 브라우저 주소창의 전체 URL을 붙여 넣어 주세요."
	case msg == "callback URL is too long":
		return "콜백 주소가 너무 깁니다. 브라우저 주소창의 전체 URL만 붙여 넣어 주세요."
	case msg == "callback URL is invalid":
		return "콜백 주소 형식이 올바르지 않습니다. 브라우저 주소창의 전체 URL을 붙여 넣어 주세요."
	case msg == "callback URL is missing code or state":
		return "콜백 주소에 code 또는 state 값이 없습니다. 로그인 뒤 브라우저 주소창의 전체 URL을 그대로 붙여 넣어 주세요."
	case msg == "oauth state mismatch":
		return "콜백 주소의 state 값이 현재 진행 중인 로그인과 맞지 않습니다. 가장 최근 /login 링크로 로그인한 전체 주소를 붙여 넣어 주세요."
	case strings.HasPrefix(msg, "oauth authorization failed:"):
		code := sanitizeInline(strings.TrimPrefix(msg, "oauth authorization failed:"), 80)
		if code != "" {
			return "OpenAI 로그인이 거부되었거나 취소되었습니다. (" + code + ")"
		}
		return "OpenAI 로그인이 거부되었거나 취소되었습니다."
	default:
		return "원인: " + sanitizeInline(msg, 200)
	}
}

func parseCommand(text string) (string, string, bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") || looksLikeCallbackPath(text) {
		return "", "", false
	}
	end := strings.IndexAny(text, " \t\r\n")
	head := text
	args := ""
	if end >= 0 {
		head = text[:end]
		args = strings.TrimSpace(text[end+1:])
	}
	tokenPart := strings.TrimPrefix(head, "/")
	if at := strings.IndexByte(tokenPart, '@'); at >= 0 {
		tokenPart = tokenPart[:at]
	}
	cmd := strings.ToLower(strings.TrimSpace(tokenPart))
	if cmd == "" {
		return "", "", false
	}
	return cmd, args, true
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

func (b *Bot) loginTimeout() time.Duration {
	if b.loginTTL > 0 {
		return b.loginTTL
	}
	return defaultLoginTTL
}

func (b *Bot) callbackListener() func() (net.Listener, error) {
	if b.listenCallback != nil {
		return b.listenCallback
	}
	return oauth.ListenCallback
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
