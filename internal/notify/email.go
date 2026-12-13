package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ResendMailer delivers transactional email through Resend for
// project features (satisfies features.Mailer structurally — the
// interface lives in internal/features to avoid an import cycle;
// this package must not import features).
//
// Honesty contract: Configured() is false without BOTH an API key
// and a From address, and SendEmail fails closed in that state.
// Callers record skipped_not_configured — never a fake send.
type ResendMailer struct {
	APIKey string
	From   string
	// BaseURL override for tests; empty = https://api.resend.com.
	BaseURL string
	Client  *http.Client
}

func NewResendMailer(apiKey, from string) *ResendMailer {
	return &ResendMailer{
		APIKey: strings.TrimSpace(apiKey),
		From:   strings.TrimSpace(from),
		Client: &http.Client{Timeout: 20 * time.Second},
	}
}

func (m *ResendMailer) Configured() bool {
	return m != nil && m.APIKey != "" && m.From != ""
}

func (m *ResendMailer) SendEmail(ctx context.Context, to, subject, textBody, htmlBody string) (string, error) {
	if !m.Configured() {
		return "", fmt.Errorf("notify: email not configured")
	}
	payload := map[string]any{
		"from":    m.From,
		"to":      []string{to},
		"subject": subject,
	}
	if textBody != "" {
		payload["text"] = textBody
	}
	if htmlBody != "" {
		payload["html"] = htmlBody
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	base := m.BaseURL
	if base == "" {
		base = "https://api.resend.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/emails", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+m.APIKey)
	req.Header.Set("Content-Type", "application/json")
	client := m.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("notify: resend status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(respBody, &out)
	return out.ID, nil
}
