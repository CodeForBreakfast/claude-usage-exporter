package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	codexIssuer = "https://auth.openai.com"
	// codexClientID is the Codex CLI's own app identity.
	codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"

	codexSignInCommand    = "codex-sign-in"
	codexCodeLifetime     = 15 * time.Minute
	codexDefaultPollEvery = 5 * time.Second
)

// codexHTTPClient waits as long as the Codex CLI does for a renewal, because
// giving up on one can lose the replacement for a spent renewal token.
var codexHTTPClient = &http.Client{Timeout: 45 * time.Second}

type codexConfig struct {
	Accounts []string
	Logins   codexLoginStore
}

func loadCodexConfig() (codexConfig, error) {
	cfg := codexConfig{Logins: codexLoginStore{dir: os.Getenv("CODEX_LOGIN_DIR")}}
	if cfg.Logins.dir == "" {
		cfg.Logins.dir = "codex-logins"
	}
	for name := range strings.SplitSeq(os.Getenv("CODEX_ACCOUNTS"), ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if slices.Contains(cfg.Accounts, name) {
			return cfg, fmt.Errorf("CODEX_ACCOUNTS names %q twice", name)
		}
		cfg.Accounts = append(cfg.Accounts, name)
	}
	return cfg, nil
}

type codexLogin struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// codexLoginStore keeps one file for each account's login.
type codexLoginStore struct{ dir string }

func (s codexLoginStore) path(account string) string {
	return filepath.Join(s.dir, url.PathEscape(account)+".json")
}

func (s codexLoginStore) load(account string) (*codexLogin, error) {
	data, err := os.ReadFile(s.path(account))
	if err != nil {
		return nil, err
	}
	var login codexLogin
	if err := json.Unmarshal(data, &login); err != nil {
		return nil, fmt.Errorf("decode %s: %w", s.path(account), err)
	}
	return &login, nil
}

// save replaces the account's login in one step, so a crash leaves either the
// old login or the new one.
func (s codexLoginStore) save(account string, login codexLogin) error {
	data, err := json.Marshal(login)
	if err != nil {
		return err
	}
	f, err := s.createTemp()
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), s.path(account)); err != nil {
		return err
	}
	return s.syncDir()
}

// syncDir makes a rename last through a power cut.
func (s codexLoginStore) syncDir() error {
	dir, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (s codexLoginStore) checkWritable() error {
	f, err := s.createTemp()
	if err != nil {
		return err
	}
	return errors.Join(f.Close(), os.Remove(f.Name()))
}

func (s codexLoginStore) createTemp() (*os.File, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(s.dir, ".login-*")
}

func runCodexSignIn(ctx context.Context, out io.Writer, issuer string, args []string) error {
	cfg, err := loadCodexConfig()
	if err != nil {
		return err
	}
	if len(args) != 1 || !slices.Contains(cfg.Accounts, args[0]) {
		return fmt.Errorf("usage: %s <account>, where CODEX_ACCOUNTS declares the account (now: %s)",
			codexSignInCommand, strings.Join(cfg.Accounts, ", "))
	}
	return signInToCodex(ctx, out, issuer, cfg.Logins, args[0])
}

// signInToCodex follows the device code sign-in of the Codex CLI, in
// codex-rs/login/src/device_code_auth.rs at https://github.com/openai/codex.
func signInToCodex(ctx context.Context, out io.Writer, issuer string, logins codexLoginStore, account string) error {
	if err := logins.checkWritable(); err != nil {
		return fmt.Errorf("the login could not be stored: %w", err)
	}

	code, err := requestCodexCode(ctx, issuer)
	if err != nil {
		return fmt.Errorf("request a sign-in code: %w", err)
	}
	fmt.Fprintf(out, "To sign in the Codex account %s, open this address in any browser:\n\n  %s\n\n"+
		"Then enter this code, which expires in %d minutes:\n\n  %s\n\nWaiting for the code to be accepted...\n",
		account, issuer+"/codex/device", int(codexCodeLifetime.Minutes()), code.UserCode)

	grant, err := waitForCodexGrant(ctx, issuer, code)
	if err != nil {
		return fmt.Errorf("wait for the code to be accepted: %w", err)
	}
	login, err := exchangeCodexGrant(ctx, issuer, grant)
	if err != nil {
		return fmt.Errorf("exchange the accepted code for a login: %w", err)
	}
	if err := logins.save(account, *login); err != nil {
		return fmt.Errorf("store the login: %w", err)
	}
	fmt.Fprintf(out, "Signed in. The login for %s is stored.\n", account)
	return nil
}

type codexDeviceCode struct {
	DeviceAuthID string      `json:"device_auth_id"`
	UserCode     string      `json:"user_code"`
	Interval     json.Number `json:"interval"`
}

func (c codexDeviceCode) pollEvery() time.Duration {
	seconds, err := c.Interval.Int64()
	if err != nil {
		return codexDefaultPollEvery
	}
	return time.Duration(seconds) * time.Second
}

type codexGrant struct {
	AuthorizationCode string `json:"authorization_code"`
	CodeVerifier      string `json:"code_verifier"`
}

func requestCodexCode(ctx context.Context, issuer string) (*codexDeviceCode, error) {
	var code codexDeviceCode
	err := postCodexJSON(ctx, issuer+"/api/accounts/deviceauth/usercode",
		map[string]string{"client_id": codexClientID}, &code)
	if err != nil {
		return nil, err
	}
	if code.DeviceAuthID == "" || code.UserCode == "" {
		return nil, errors.New("the response holds no code")
	}
	return &code, nil
}

func waitForCodexGrant(ctx context.Context, issuer string, code *codexDeviceCode) (*codexGrant, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, codexCodeLifetime, errors.New("the code expired"))
	defer cancel()
	for {
		var grant codexGrant
		err := postCodexJSON(ctx, issuer+"/api/accounts/deviceauth/token",
			map[string]string{"device_auth_id": code.DeviceAuthID, "user_code": code.UserCode}, &grant)
		var status httpStatusError
		pending := errors.As(err, &status) && (status == http.StatusForbidden || status == http.StatusNotFound)
		switch {
		case err == nil:
			return &grant, nil
		case ctx.Err() != nil:
			return nil, context.Cause(ctx)
		case !pending:
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-time.After(code.pollEvery()):
		}
	}
}

func exchangeCodexGrant(ctx context.Context, issuer string, grant *codexGrant) (*codexLogin, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {grant.AuthorizationCode},
		"redirect_uri":  {issuer + "/deviceauth/callback"},
		"client_id":     {codexClientID},
		"code_verifier": {grant.CodeVerifier},
	}
	var login codexLogin
	err := postCodex(ctx, issuer+"/oauth/token", "application/x-www-form-urlencoded",
		strings.NewReader(form.Encode()), &login)
	if err != nil {
		return nil, err
	}
	if login.IDToken == "" || login.AccessToken == "" || login.RefreshToken == "" {
		return nil, errors.New("the response lacks a token")
	}
	return &login, nil
}

type httpStatusError int

func (e httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", int(e)) }

// codexRefusal is a refused request. It holds the error code OpenAI gave and
// nothing else from the reply, which may repeat a token.
type codexRefusal struct {
	httpStatusError
	code string
}

func (e codexRefusal) Unwrap() error { return e.httpStatusError }

func (e codexRefusal) Error() string {
	if e.code == "" {
		return e.httpStatusError.Error()
	}
	return fmt.Sprintf("%v (%s)", e.httpStatusError, e.code)
}

var codexErrorCode = regexp.MustCompile(`^[a-z_]{1,64}$`)

func readCodexRefusal(resp *http.Response) codexRefusal {
	refusal := codexRefusal{httpStatusError: httpStatusError(resp.StatusCode)}
	var body struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err != nil {
		return refusal
	}
	var code string
	var detail struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(body.Error, &code) != nil && json.Unmarshal(body.Error, &detail) == nil {
		code = detail.Code
	}
	if codexErrorCode.MatchString(code) {
		refusal.code = code
	}
	return refusal
}

func postCodexJSON(ctx context.Context, url string, body, result any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return postCodex(ctx, url, "application/json", bytes.NewReader(data), result)
}

func postCodex(ctx context.Context, url, contentType string, body io.Reader, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	return sendCodex(req, result)
}

func sendCodex(req *http.Request, result any) error {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := codexHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return readCodexRefusal(resp)
	}
	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}
