package admin

import (
	"context"
	"net/http"
	"strings"

	"codex-gateway/internal/store"
	"codex-gateway/internal/telegram"
)

func (s *Server) telegramClient() *telegram.Client {
	if s.Telegram != nil {
		return s.Telegram
	}
	return telegram.NewClient("")
}

func (s *Server) telegramJSON(ctx context.Context) map[string]any {
	cfg, err := s.Store.LoadTelegram(ctx)
	if err != nil {
		s.logger().Warn("load telegram state failed", "err", err)
		return map[string]any{
			"configured":    false,
			"chat_id":       "",
			"has_bot_token": false,
		}
	}
	return map[string]any{
		"configured":    cfg.ChatID != "" && cfg.BotToken != "",
		"chat_id":       cfg.ChatID,
		"has_bot_token": cfg.BotToken != "",
	}
}

func (s *Server) resolveTelegramInput(ctx context.Context, chatID, botToken string) (store.TelegramConfig, error) {
	chatID = strings.TrimSpace(chatID)
	botToken = strings.TrimSpace(botToken)
	existing, err := s.Store.LoadTelegram(ctx)
	if err != nil {
		return store.TelegramConfig{}, err
	}
	if chatID == "" {
		chatID = existing.ChatID
	}
	if botToken == "" {
		botToken = existing.BotToken
	}
	return store.TelegramConfig{ChatID: chatID, BotToken: botToken}, nil
}

func (s *Server) saveTelegram(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ChatID   string `json:"chat_id"`
		BotToken string `json:"bot_token"`
	}
	if !decode(w, r, &body) {
		return
	}
	chatID := strings.TrimSpace(body.ChatID)
	botToken := strings.TrimSpace(body.BotToken)
	if botToken == "" {
		existing, err := s.Store.LoadTelegram(r.Context())
		if err != nil {
			s.internal(w, err)
			return
		}
		botToken = existing.BotToken
	}
	if err := telegram.ValidateChatID(chatID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := telegram.ValidateBotToken(botToken); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.Store.SaveTelegram(r.Context(), store.TelegramConfig{
		ChatID:   chatID,
		BotToken: botToken,
	}); err != nil {
		s.internal(w, err)
		return
	}
	if s.OnTelegramChange != nil {
		s.OnTelegramChange()
	}
	writeJSON(w, http.StatusOK, map[string]any{"telegram": s.telegramJSON(r.Context())})
}

func (s *Server) testTelegram(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ChatID   string `json:"chat_id"`
		BotToken string `json:"bot_token"`
	}
	if !decode(w, r, &body) {
		return
	}
	cfg, err := s.resolveTelegramInput(r.Context(), body.ChatID, body.BotToken)
	if err != nil {
		s.internal(w, err)
		return
	}
	if err := telegram.ValidateChatID(cfg.ChatID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := telegram.ValidateBotToken(cfg.BotToken); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.telegramClient().SendTest(r.Context(), cfg); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) deleteTelegram(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteTelegram(r.Context()); err != nil {
		s.internal(w, err)
		return
	}
	if s.OnTelegramChange != nil {
		s.OnTelegramChange()
	}
	writeJSON(w, http.StatusOK, map[string]any{"telegram": s.telegramJSON(r.Context())})
}
