package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"time"
)

const (
	codexBackend = "https://chatgpt.com/backend-api"

	// codexMainLimit is the id the Codex CLI gives the limit that the reply
	// leaves unnamed.
	codexMainLimit = "codex"

	codexRenewBeforeExpiry = 5 * time.Minute
)

var errCodexNeedsSignIn = errors.New("the account needs signing in")

// codexReading is one window of one limit.
// resetsAt is zero when the reply gave no reset time.
type codexReading struct {
	limitID     string
	limitName   string
	window      time.Duration
	usedPercent float64
	resetsAt    time.Time
}

type codexLimit struct {
	Primary   *codexWindow `json:"primary_window"`
	Secondary *codexWindow `json:"secondary_window"`
}

type codexWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	WindowSeconds int64   `json:"limit_window_seconds"`
	ResetAt       int64   `json:"reset_at"`
}

type codexUsageResponse struct {
	RateLimit        *codexLimit `json:"rate_limit"`
	AdditionalLimits []struct {
		Name           string      `json:"limit_name"`
		MeteredFeature string      `json:"metered_feature"`
		RateLimit      *codexLimit `json:"rate_limit"`
	} `json:"additional_rate_limits"`
}

func (r codexUsageResponse) readings() []codexReading {
	var readings []codexReading
	add := func(id, name string, limit *codexLimit) {
		if limit == nil {
			return
		}
		for _, w := range []*codexWindow{limit.Primary, limit.Secondary} {
			if w == nil {
				continue
			}
			reading := codexReading{
				limitID:     id,
				limitName:   name,
				window:      time.Duration(w.WindowSeconds) * time.Second,
				usedPercent: w.UsedPercent,
			}
			if w.ResetAt != 0 {
				reading.resetsAt = time.Unix(w.ResetAt, 0)
			}
			readings = append(readings, reading)
		}
	}
	add(codexMainLimit, codexMainLimit, r.RateLimit)
	for _, limit := range r.AdditionalLimits {
		add(limit.MeteredFeature, limit.Name, limit.RateLimit)
	}
	return readings
}

// codexClient reads one account's quota and keeps its login renewed. Only one
// client may use a login, because a renewal can spend the renewal token.
type codexClient struct {
	account string
	logins  codexLoginStore
	issuer  string
	backend string

	// refused is the renewal token of a login that OpenAI will not renew.
	refused string
	// unstored is a renewed login that could not be saved.
	unstored *codexRenewedLogin
	// renewalDidNotHelp stops a renewal at every read while OpenAI refuses
	// the tokens it has only just issued.
	renewalDidNotHelp bool
}

type codexRenewedLogin struct {
	replaces, login codexLogin
}

// readQuota follows get_rate_limits_with_reset_credits in
// codex-rs/backend-client/src/client.rs at https://github.com/openai/codex.
func (c *codexClient) readQuota(ctx context.Context) ([]codexReading, error) {
	login, err := c.currentLogin()
	if err != nil {
		return nil, err
	}
	if login.accessExpiresBefore(time.Now().Add(codexRenewBeforeExpiry)) {
		if login, err = c.renew(ctx, login); err != nil {
			return nil, err
		}
	}

	usage, err := c.fetchUsage(ctx, login)
	var status httpStatusError
	if errors.As(err, &status) && status == http.StatusUnauthorized && !c.renewalDidNotHelp {
		if login, err = c.renew(ctx, login); err != nil {
			return nil, err
		}
		usage, err = c.fetchUsage(ctx, login)
		c.renewalDidNotHelp = err != nil
	}
	if err != nil {
		return nil, fmt.Errorf("read quota: %w", err)
	}
	c.renewalDidNotHelp = false
	return usage.readings(), nil
}

// currentLogin reads the store each time, so that a sign-in made while the
// exporter runs takes effect.
func (c *codexClient) currentLogin() (*codexLogin, error) {
	login, err := c.logins.load(c.account)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: it has no stored login", errCodexNeedsSignIn)
	}
	if err != nil {
		return nil, fmt.Errorf("read login: %w", err)
	}
	if c.unstored != nil && c.unstored.replaces == *login {
		return c.store(*c.unstored)
	}
	c.unstored = nil
	if login.RefreshToken == c.refused {
		return nil, fmt.Errorf("%w: OpenAI refused to renew the stored login", errCodexNeedsSignIn)
	}
	return login, nil
}

func (c *codexClient) store(renewed codexRenewedLogin) (*codexLogin, error) {
	if err := c.logins.save(c.account, renewed.login); err != nil {
		c.unstored = &renewed
		return nil, fmt.Errorf("store the renewed login: %w", err)
	}
	c.unstored = nil
	return &renewed.login, nil
}

// renew follows request_chatgpt_token_refresh in
// codex-rs/login/src/auth/manager.rs at https://github.com/openai/codex.
func (c *codexClient) renew(ctx context.Context, login *codexLogin) (*codexLogin, error) {
	if err := c.logins.checkWritable(); err != nil {
		return nil, fmt.Errorf("the renewed login could not be stored: %w", err)
	}
	var issued codexLogin
	err := postCodexJSON(ctx, c.issuer+"/oauth/token", map[string]string{
		"client_id":     codexClientID,
		"grant_type":    "refresh_token",
		"refresh_token": login.RefreshToken,
	}, &issued)
	if refusesCodexRenewal(err) {
		c.refused = login.RefreshToken
		return nil, fmt.Errorf("%w: OpenAI refused to renew its login: %w", errCodexNeedsSignIn, err)
	}
	if err != nil {
		return nil, fmt.Errorf("renew login: %w", err)
	}
	if issued.AccessToken == "" {
		return nil, errors.New("renew login: the response holds no access token")
	}
	if issued.IDToken == "" {
		issued.IDToken = login.IDToken
	}
	if issued.RefreshToken == "" {
		issued.RefreshToken = login.RefreshToken
	}
	return c.store(codexRenewedLogin{replaces: *login, login: issued})
}

func refusesCodexRenewal(err error) bool {
	var refusal codexRefusal
	if !errors.As(err, &refusal) {
		return false
	}
	switch refusal.code {
	case "refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated", "invalid_grant":
		return true
	}
	return refusal.httpStatusError == http.StatusUnauthorized
}

func (c *codexClient) fetchUsage(ctx context.Context, login *codexLogin) (*codexUsageResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.backend+"/wham/usage", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+login.AccessToken)
	if id := login.workspaceID(); id != "" {
		req.Header.Set("ChatGPT-Account-ID", id)
	}
	var usage codexUsageResponse
	if err := sendCodex(req, &usage); err != nil {
		return nil, err
	}
	return &usage, nil
}

// accessExpiresBefore is false for a token whose expiry cannot be read. OpenAI
// refuses such a token once it has expired, and that leads to a renewal too.
func (l *codexLogin) accessExpiresBefore(t time.Time) bool {
	var claims struct {
		Expires int64 `json:"exp"`
	}
	if err := decodeJWTClaims(l.AccessToken, &claims); err != nil || claims.Expires == 0 {
		return false
	}
	return time.Unix(claims.Expires, 0).Before(t)
}

func (l *codexLogin) workspaceID() string {
	var claims struct {
		Auth struct {
			AccountID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if err := decodeJWTClaims(l.IDToken, &claims); err != nil {
		return ""
	}
	return claims.Auth.AccountID
}

func decodeJWTClaims(token string, claims any) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return errors.New("not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return err
	}
	return json.Unmarshal(payload, claims)
}
