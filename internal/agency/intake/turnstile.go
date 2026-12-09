package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// defaultTurnstileEndpoint is the Cloudflare Turnstile siteverify API.
const defaultTurnstileEndpoint = "https://challenges.cloudflare.com/turnstile/v0/siteverify"

// turnstileResponse is the slice of the siteverify JSON the lead handler
// acts on. success=false carries machine-readable error-codes; action is
// set only when the widget was rendered with an action name ("lead").
type turnstileResponse struct {
	Success    bool     `json:"success"`
	Action     string   `json:"action"`
	ErrorCodes []string `json:"error-codes"`
}

// turnstileVerifier verifies one token against siteverify. A non-nil
// error is a transport/decode failure (the handler fails closed with
// 503); a parsed response with Success=false is a verification failure.
type turnstileVerifier func(ctx context.Context, secret, token, remoteIP string) (turnstileResponse, error)

// verifyTurnstileAt POSTs the siteverify form (secret, response,
// remoteip) to endpoint with a 5s timeout and parses the reply.
func verifyTurnstileAt(ctx context.Context, endpoint, secret, token, remoteIP string) (turnstileResponse, error) {
	form := url.Values{}
	form.Set("secret", secret)
	form.Set("response", token)
	if remoteIP != "" {
		form.Set("remoteip", remoteIP)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return turnstileResponse{}, fmt.Errorf("turnstile: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return turnstileResponse{}, fmt.Errorf("turnstile: verify: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return turnstileResponse{}, fmt.Errorf("turnstile: verify: unexpected status %d", resp.StatusCode)
	}
	var out turnstileResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return turnstileResponse{}, fmt.Errorf("turnstile: decode response: %w", err)
	}
	return out, nil
}
