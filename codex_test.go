package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// openAIStandIn plays OpenAI's sign-in service. The code it issues counts as
// accepted once it has been polled pendingPolls times.
type openAIStandIn struct {
	*httptest.Server
	pendingPolls  int
	refusedPath   string
	refusedStatus int
	exchange      url.Values
	requested     []string

	// current is the login whose tokens the service accepts.
	current codexLogin
	// renewed is what a renewal issues. onRenewal runs before it is sent.
	renewed        map[string]string
	onRenewal      func()
	refusedRenewal string
	quota          string
	onQuotaRead    func()
}

func (s *openAIStandIn) count(path string) int {
	n := 0
	for _, requested := range s.requested {
		if requested == path {
			n++
		}
	}
	return n
}

func (s *openAIStandIn) renew(w http.ResponseWriter, r *http.Request) {
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
		body["client_id"] != codexClientID || body["grant_type"] != "refresh_token" {
		http.Error(w, "bad renewal", http.StatusBadRequest)
		return
	}
	if s.refusedRenewal != "" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(s.refusedRenewal))
		return
	}
	if body["refresh_token"] != s.current.RefreshToken {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"refresh_token_reused","message":"secret-in-body"}}`))
		return
	}
	if s.onRenewal != nil {
		s.onRenewal()
	}
	s.current.AccessToken = s.renewed["access_token"]
	if token := s.renewed["refresh_token"]; token != "" {
		s.current.RefreshToken = token
	}
	writeJSON(w, s.renewed)
}

func (s *openAIStandIn) serveQuota(w http.ResponseWriter, r *http.Request) {
	if s.onQuotaRead != nil {
		s.onQuotaRead()
	}
	if r.Header.Get("Authorization") != "Bearer "+s.current.AccessToken {
		http.Error(w, "secret-in-body", http.StatusUnauthorized)
		return
	}
	if r.Header.Get("ChatGPT-Account-ID") != "workspace-1" {
		http.Error(w, "wrong account", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(s.quota))
}

func startOpenAIStandIn(t *testing.T) *openAIStandIn {
	t.Helper()
	s := &openAIStandIn{pendingPolls: 1}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/accounts/deviceauth/usercode", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["client_id"] != codexClientID {
			http.Error(w, "unknown client", http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]string{"device_auth_id": "device-1", "user_code": "ABCD-12345", "interval": "0"})
	})
	mux.HandleFunc("POST /api/accounts/deviceauth/token", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
			body["device_auth_id"] != "device-1" || body["user_code"] != "ABCD-12345" {
			http.Error(w, "unknown device", http.StatusBadRequest)
			return
		}
		if s.pendingPolls > 0 {
			s.pendingPolls--
			http.Error(w, "pending", http.StatusForbidden)
			return
		}
		writeJSON(w, map[string]string{
			"authorization_code": "auth-code-1", "code_challenge": "challenge-1", "code_verifier": "verifier-1"})
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") == "application/json" {
			s.renew(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		s.exchange = r.PostForm
		writeJSON(w, map[string]string{
			"id_token": "id-token-1", "access_token": "access-token-1", "refresh_token": "refresh-token-1"})
	})
	mux.HandleFunc("GET /wham/usage", s.serveQuota)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requested = append(s.requested, r.URL.Path)
		if r.URL.Path == s.refusedPath {
			http.Error(w, "secret-in-body", s.refusedStatus)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestCodexSignInStoresALoginThatALaterRunFinds(t *testing.T) {
	openAI := startOpenAIStandIn(t)
	dir := filepath.Join(t.TempDir(), "logins")
	var out bytes.Buffer

	if err := signInToCodex(t.Context(), &out, openAI.URL, codexLoginStore{dir}, "alice@example.com"); err != nil {
		t.Fatalf("sign in: %v", err)
	}

	for _, want := range []string{"ABCD-12345", openAI.URL + "/codex/device"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output does not show %q:\n%s", want, out.String())
		}
	}
	for _, token := range []string{"id-token-1", "access-token-1", "refresh-token-1"} {
		if strings.Contains(out.String(), token) {
			t.Errorf("output shows the token %q", token)
		}
	}

	wantExchange := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {"auth-code-1"},
		"redirect_uri":  {openAI.URL + "/deviceauth/callback"},
		"client_id":     {codexClientID},
		"code_verifier": {"verifier-1"},
	}
	if got := openAI.exchange.Encode(); got != wantExchange.Encode() {
		t.Errorf("token exchange sent %s, want %s", got, wantExchange.Encode())
	}

	login, err := codexLoginStore{dir}.load("alice@example.com")
	if err != nil {
		t.Fatalf("load the stored login: %v", err)
	}
	want := codexLogin{IDToken: "id-token-1", AccessToken: "access-token-1", RefreshToken: "refresh-token-1"}
	if *login != want {
		t.Errorf("stored login differs from the one OpenAI issued")
	}
}

func TestCodexSignInFailureLeavesTheEarlierLogin(t *testing.T) {
	for _, tt := range []struct {
		name, path string
		status     int
		wantErr    string
	}{
		{"no code issued", "/api/accounts/deviceauth/usercode", 503, "request a sign-in code: HTTP 503"},
		{"code refused", "/api/accounts/deviceauth/token", 401, "wait for the code to be accepted: HTTP 401"},
		{"exchange refused", "/oauth/token", 400, "exchange the accepted code for a login: HTTP 400"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			openAI := startOpenAIStandIn(t)
			openAI.refusedPath, openAI.refusedStatus = tt.path, tt.status
			store := codexLoginStore{t.TempDir()}
			earlier := codexLogin{IDToken: "id-0", AccessToken: "access-0", RefreshToken: "refresh-0"}
			if err := store.save("alice", earlier); err != nil {
				t.Fatal(err)
			}

			err := signInToCodex(t.Context(), &bytes.Buffer{}, openAI.URL, store, "alice")

			if err == nil || err.Error() != tt.wantErr {
				t.Errorf("got error %v, want %q", err, tt.wantErr)
			}
			if login, err := store.load("alice"); err != nil || *login != earlier {
				t.Errorf("the earlier login was not kept (load error: %v)", err)
			}
		})
	}
}

func TestCodexSignInAsksForNoCodeWhenTheLoginCannotBeStored(t *testing.T) {
	openAI := startOpenAIStandIn(t)
	blocked := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	err := signInToCodex(t.Context(), &bytes.Buffer{}, openAI.URL, codexLoginStore{blocked}, "alice")

	if err == nil {
		t.Error("sign-in succeeded with nowhere to store the login")
	}
	if len(openAI.requested) != 0 {
		t.Errorf("asked OpenAI for %v before finding that out", openAI.requested)
	}
}

func TestCodexLoginsAreKeptApartInsideTheDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "logins")
	store := codexLoginStore{dir}
	accounts := []string{"alice", "../alice", "a/b", "a%2Fb", "."}
	for _, account := range accounts {
		if err := store.save(account, codexLogin{RefreshToken: account}); err != nil {
			t.Fatalf("save %q: %v", account, err)
		}
	}

	for _, account := range accounts {
		login, err := store.load(account)
		if err != nil {
			t.Fatalf("load %q: %v", account, err)
		}
		if login.RefreshToken != account {
			t.Errorf("%q was given the login of %q", account, login.RefreshToken)
		}
	}

	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(accounts) {
		t.Errorf("found %d files, want one for each of %d accounts", len(files), len(accounts))
	}
	for _, f := range files {
		info, err := f.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v, want only its owner to read it", f.Name(), info.Mode())
		}
	}
	if outside, _ := os.ReadDir(parent); len(outside) != 1 {
		t.Errorf("a login was written outside the directory: %v", outside)
	}
}

func TestLoadCodexConfig(t *testing.T) {
	for _, tt := range []struct {
		name, accounts string
		want           []string
		wantErr        bool
	}{
		{name: "none declared", accounts: ""},
		{name: "one", accounts: "alice@example.com", want: []string{"alice@example.com"}},
		{name: "several", accounts: "personal, work,", want: []string{"personal", "work"}},
		{name: "the same one twice", accounts: "work,work", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CODEX_ACCOUNTS", tt.accounts)
			t.Setenv("CODEX_LOGIN_DIR", "/somewhere")

			cfg, err := loadCodexConfig()

			if (err != nil) != tt.wantErr {
				t.Fatalf("got error %v, want an error: %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if !slices.Equal(cfg.Accounts, tt.want) {
				t.Errorf("got accounts %v, want %v", cfg.Accounts, tt.want)
			}
			if cfg.Logins.dir != "/somewhere" {
				t.Errorf("got login directory %q", cfg.Logins.dir)
			}
		})
	}
}

func TestCodexSignInCommandRefusesAnUndeclaredAccount(t *testing.T) {
	t.Setenv("CODEX_ACCOUNTS", "personal,work")
	t.Setenv("CODEX_LOGIN_DIR", t.TempDir())

	for _, args := range [][]string{{}, {"wrok"}, {"personal", "work"}} {
		err := runCodexSignIn(t.Context(), &bytes.Buffer{}, "http://unused.invalid", args)
		if err == nil || !strings.Contains(err.Error(), "personal, work") {
			t.Errorf("args %q: got error %v, want one that names the declared accounts", args, err)
		}
	}
}
