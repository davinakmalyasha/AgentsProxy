// Package notify delivers outbound notifications. Email is the only
// automated channel: it goes out through Resend when configured, and
// fails closed otherwise — a notification is never silently dropped
// while callers record success.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/httpx"
)

// Service sends agency notifications.
type Service struct {
	logger     *slog.Logger
	resendKey  string
	resendFrom string
	client     *http.Client
}

// New builds a notification service.
func New(logger *slog.Logger) *Service {
	return &Service{logger: logger, client: httpx.NewClient(15 * time.Second)}
}

func maskRecipient(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= 4 {
		return "***"
	}
	return "***" + s[len(s)-4:]
}

// WithResend enables real email delivery via Resend. Without it SendEmail
// stays log-only (dev); callers needing delivery must fail closed.
func (s *Service) WithResend(apiKey, from string) *Service {
	s.resendKey = apiKey
	s.resendFrom = from
	return s
}

// ResendConfigured reports whether real email delivery is available.
func (s *Service) ResendConfigured() bool { return s.resendKey != "" && s.resendFrom != "" }

// ErrEmailNotConfigured is returned by SendEmail when no Resend key/from
// is configured. Callers must surface it (or probe ResendConfigured)
// instead of recording a delivery that never happened.
var ErrEmailNotConfigured = fmt.Errorf("notify: email delivery not configured (set RESEND_API_KEY and EMAIL_FROM)")

// SendEmail delivers via Resend. Unconfigured it fails closed with
// ErrEmailNotConfigured; there is deliberately no log-only mode, because
// a log line is not a delivered message.
func (s *Service) SendEmail(ctx context.Context, to, subject, html string) error {
	if !s.ResendConfigured() {
		return ErrEmailNotConfigured
	}
	body, _ := json.Marshal(map[string]any{"from": s.resendFrom, "to": []string{to}, "subject": subject, "html": html})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.resendKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("resend: status %d", resp.StatusCode)
	}
	return nil
}

// Telegram posts agency alerts via the Bot API when configured.
type Telegram struct {
	logger *slog.Logger
	bot    string
	chatID string
	client *http.Client
}

// NewTelegram builds a Telegram poster. Empty bot/chat disables delivery.
func NewTelegram(logger *slog.Logger, bot, chatID string) *Telegram {
	return &Telegram{logger: logger, bot: bot, chatID: chatID, client: httpx.NewClient(15 * time.Second)}
}

// ErrTelegramNotConfigured surfaces an unconfigured poster instead of
// pretending delivery. Worker jobs log it and move on.
var ErrTelegramNotConfigured = fmt.Errorf("notify: telegram not configured (set TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID)")

// Post sends a message. Unconfigured it fails closed with
// ErrTelegramNotConfigured.
func (t *Telegram) Post(ctx context.Context, message string) error {
	if t.bot == "" || t.chatID == "" {
		return ErrTelegramNotConfigured
	}
	body, _ := json.Marshal(map[string]any{"chat_id": t.chatID, "text": message})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://api.telegram.org/bot"+t.bot+"/sendMessage", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		// The URL contains the bot token; never return the *url.Error.
		return fmt.Errorf("telegram: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("telegram: status %d", resp.StatusCode)
	}
	return nil
}
