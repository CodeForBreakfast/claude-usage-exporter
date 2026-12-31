package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	usagePath = "/wham/usage"
	tokenPath = "/oauth/token"
)

func fakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "header." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

func accessTokenExpiring(t *testing.T, at time.Time, id string) string {
	return fakeJWT(t, map[string]any{"exp": at.Unix(), "jti": id})
}

// signedInCodex gives a client whose stored login the stand-in accepts.
func signedInCodex(t *testing.T, accessExpires time.Time) (*openAIStandIn, *codexClient) {
	t.Helper()
	openAI := startOpenAIStandIn(t)
	openAI.current = codexLogin{
		IDToken: fakeJWT(t, map[string]any{
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "workspace-1"}}),
		AccessToken:  accessTokenExpiring(t, accessExpires, "first"),
		RefreshToken: "refresh-1",
	}
	openAI.renewed = map[string]string{
		"id_token":      openAI.current.IDToken,
		"access_token":  accessTokenExpiring(t, time.Now().Add(240*time.Hour), "second"),
		"refresh_token": "refresh-2",
	}
	openAI.quota = `{"rate_limit":{"primary_window":{"used_percent":12,"limit_window_seconds":604800,"reset_at":1900000000}}}`
	client := newStandInClient(openAI, codexLoginStore{t.TempDir()})
	if err := client.logins.save("alice", openAI.current); err != nil {
		t.Fatal(err)
	}
	return openAI, client
}

func newStandInClient(openAI *openAIStandIn, logins codexLoginStore) *codexClient {
	return &codexClient{account: "alice", logins: logins, issuer: openAI.URL, backend: openAI.URL}
}

func requireQuotaRead(t *testing.T, client *codexClient) {
	t.Helper()
	if _, err := client.readQuota(t.Context()); err != nil {
		t.Fatalf("read quota: %v", err)
	}
}

func TestCodexQuotaListsEveryWindowReported(t *testing.T) {
	const window = `{"used_percent":%,"limit_window_seconds":18000,"reset_after_seconds":60,"reset_at":1900000000}`
	reading := func(limit, name string, percent float64) codexReading {
		return codexReading{limitID: limit, limitName: name, usedPercent: percent,
			window: 5 * time.Hour, resetsAt: time.Unix(1900000000, 0)}
	}
	weekly := func(limit, name string, percent float64) codexReading {
		r := reading(limit, name, percent)
		r.window = 7 * 24 * time.Hour
		return r
	}
	at := func(percent string) string { return strings.Replace(window, "%", percent, 1) }
	weeklyAt := func(percent string) string { return strings.Replace(at(percent), "18000", "604800", 1) }

	for _, tt := range []struct {
		name, reply string
		want        []codexReading
	}{
		{"one window", `{"plan_type":"pro","rate_limit":{"primary_window":` + weeklyAt("12") + `,"secondary_window":null}}`,
			[]codexReading{weekly("codex", "codex", 12)}},
		{"two windows", `{"rate_limit":{"primary_window":` + at("3") + `,"secondary_window":` + weeklyAt("40") + `}}`,
			[]codexReading{reading("codex", "codex", 3), weekly("codex", "codex", 40)}},
		{"only the second window", `{"rate_limit":{"primary_window":null,"secondary_window":` + weeklyAt("40") + `}}`,
			[]codexReading{weekly("codex", "codex", 40)}},
		{"a further limit", `{"rate_limit":{"primary_window":` + weeklyAt("12") + `},"additional_rate_limits":[
			{"limit_name":"Example Model","metered_feature":"example_model","rate_limit":{"primary_window":` + at("7") + `}},
			{"limit_name":"Unused","metered_feature":"unused","rate_limit":null}]}`,
			[]codexReading{weekly("codex", "codex", 12), reading("example_model", "Example Model", 7)}},
		{"no limits", `{"rate_limit":null,"additional_rate_limits":null}`, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			openAI, client := signedInCodex(t, time.Now().Add(time.Hour))
			openAI.quota = tt.reply

			got, err := client.readQuota(t.Context())

			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
			if n := openAI.count(tokenPath); n != 0 {
				t.Errorf("renewed a login that was still good %d time(s)", n)
			}
		})
	}
}

func TestCodexLoginIsRenewedAndStoredBeforeItIsUsed(t *testing.T) {
	for _, tt := range []struct {
		name          string
		accessExpires time.Time
		revoked       bool
		wantReads     int
	}{
		{name: "access token about to expire", accessExpires: time.Now().Add(time.Minute), wantReads: 1},
		{name: "access token refused early", accessExpires: time.Now().Add(time.Hour), revoked: true, wantReads: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			openAI, client := signedInCodex(t, tt.accessExpires)
			if tt.revoked {
				openAI.current.AccessToken = "revoked"
			}
			openAI.onRenewal = func() {
				openAI.onQuotaRead = func() {
					if stored, err := client.logins.load("alice"); err != nil || stored.RefreshToken != "refresh-2" {
						t.Errorf("the renewed login was used before it was stored (load error: %v)", err)
					}
				}
			}

			requireQuotaRead(t, client)

			if n := openAI.count(usagePath); n != tt.wantReads {
				t.Errorf("read the quota %d time(s), want %d", n, tt.wantReads)
			}
			restarted := newStandInClient(openAI, client.logins)
			requireQuotaRead(t, restarted)
			if n := openAI.count(tokenPath); n != 1 {
				t.Errorf("renewed %d time(s) across a restart, want 1", n)
			}
		})
	}
}

func TestCodexRenewalKeepsTheTokensOpenAILeavesOut(t *testing.T) {
	openAI, client := signedInCodex(t, time.Now())
	idToken := openAI.current.IDToken
	delete(openAI.renewed, "id_token")
	delete(openAI.renewed, "refresh_token")

	requireQuotaRead(t, client)

	want := codexLogin{IDToken: idToken, AccessToken: openAI.renewed["access_token"], RefreshToken: "refresh-1"}
	if stored, err := client.logins.load("alice"); err != nil || *stored != want {
		t.Errorf("the stored login is not the old one with a new access token (load error: %v)", err)
	}
}

func TestCodexAccountNeedsSigningInWithoutALogin(t *testing.T) {
	client := &codexClient{account: "alice", logins: codexLoginStore{t.TempDir()}}
	if _, err := client.readQuota(t.Context()); !errors.Is(err, errCodexNeedsSignIn) {
		t.Errorf("got error %v, want one that asks for a sign-in", err)
	}
}

func TestCodexRefusedLoginIsNotTriedAgainUntilTheNextSignIn(t *testing.T) {
	for _, refusal := range []string{
		`{"error":{"code":"refresh_token_expired","message":"secret-in-body"}}`,
		`{"error":"invalid_grant"}`,
		`not JSON, secret-in-body`,
	} {
		t.Run(refusal, func(t *testing.T) {
			openAI, client := signedInCodex(t, time.Now())
			earlier := openAI.current
			openAI.refusedRenewal = refusal

			for range 2 {
				_, err := client.readQuota(t.Context())
				if !errors.Is(err, errCodexNeedsSignIn) {
					t.Fatalf("got error %v, want one that asks for a sign-in", err)
				}
				if strings.Contains(err.Error(), "secret-in-body") {
					t.Errorf("the error repeats what OpenAI sent: %v", err)
				}
			}
			if n := openAI.count(tokenPath); n != 1 {
				t.Errorf("sent the refused login %d time(s), want 1", n)
			}
			if stored, err := client.logins.load("alice"); err != nil || *stored != earlier {
				t.Errorf("the stored login changed (load error: %v)", err)
			}

			openAI.refusedRenewal = ""
			openAI.current.AccessToken = accessTokenExpiring(t, time.Now().Add(time.Hour), "signed in again")
			openAI.current.RefreshToken = "refresh-9"
			if err := client.logins.save("alice", openAI.current); err != nil {
				t.Fatal(err)
			}
			requireQuotaRead(t, client)
		})
	}
}

func TestCodexRenewalFailureThatMayPassIsTriedAgain(t *testing.T) {
	openAI, client := signedInCodex(t, time.Now())
	openAI.refusedPath, openAI.refusedStatus = tokenPath, 503

	_, err := client.readQuota(t.Context())
	if err == nil || errors.Is(err, errCodexNeedsSignIn) || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("got error %v, want HTTP 503 and no call for a sign-in", err)
	}

	openAI.refusedPath = ""
	requireQuotaRead(t, client)
}

func TestCodexRenewedLoginSurvivesAFailureToStoreIt(t *testing.T) {
	openAI, client := signedInCodex(t, time.Now())
	setMode := func(mode os.FileMode) {
		if err := os.Chmod(client.logins.dir, mode); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { setMode(0o700) })
	openAI.onRenewal = func() { setMode(0o500) }

	if _, err := client.readQuota(t.Context()); err == nil || errors.Is(err, errCodexNeedsSignIn) {
		t.Fatalf("got error %v, want a failure to store the login", err)
	}
	if n := openAI.count(usagePath); n != 0 {
		t.Error("used a login that was not stored")
	}

	setMode(0o700)
	requireQuotaRead(t, client)
	if n := openAI.count(tokenPath); n != 1 {
		t.Errorf("renewed %d time(s), want 1", n)
	}
	if stored, err := client.logins.load("alice"); err != nil || stored.RefreshToken != "refresh-2" {
		t.Errorf("the renewed login was not stored in the end (load error: %v)", err)
	}
}

func TestCodexLoginIsNotRenewedWhenItCannotBeStored(t *testing.T) {
	openAI, client := signedInCodex(t, time.Now())
	if err := os.Chmod(client.logins.dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(client.logins.dir, 0o700) })

	if _, err := client.readQuota(t.Context()); err == nil {
		t.Error("the read succeeded with nowhere to store the renewed login")
	}
	if n := openAI.count(tokenPath); n != 0 {
		t.Error("spent the renewal token with nowhere to store its replacement")
	}
}

func TestCodexLoginIsNotRenewedOverAndOverWhenReadsStayRefused(t *testing.T) {
	openAI, client := signedInCodex(t, time.Now().Add(time.Hour))
	openAI.refusedPath, openAI.refusedStatus = usagePath, 401

	for range 3 {
		if _, err := client.readQuota(t.Context()); err == nil || errors.Is(err, errCodexNeedsSignIn) {
			t.Fatalf("got error %v, want a refused read", err)
		}
	}
	if n := openAI.count(tokenPath); n != 1 {
		t.Errorf("renewed %d time(s), want 1", n)
	}

	openAI.refusedPath = ""
	requireQuotaRead(t, client)
}

func TestCodexSignInReplacesARenewedLoginThatWasNotStored(t *testing.T) {
	openAI, client := signedInCodex(t, time.Now())
	openAI.onRenewal = func() { _ = os.Chmod(client.logins.dir, 0o500) }
	t.Cleanup(func() { _ = os.Chmod(client.logins.dir, 0o700) })
	if _, err := client.readQuota(t.Context()); err == nil {
		t.Fatal("the renewed login was stored")
	}

	if err := os.Chmod(client.logins.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	openAI.current.AccessToken = accessTokenExpiring(t, time.Now().Add(time.Hour), "signed in again")
	openAI.current.RefreshToken = "refresh-9"
	if err := client.logins.save("alice", openAI.current); err != nil {
		t.Fatal(err)
	}
	requireQuotaRead(t, client)
	if stored, err := client.logins.load("alice"); err != nil || stored.RefreshToken != "refresh-9" {
		t.Errorf("the new sign-in was overwritten (load error: %v)", err)
	}
}
