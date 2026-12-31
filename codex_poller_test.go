package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/sdk/metric"
)

var codexPace = pollerConfig{
	ActiveInterval: 30 * time.Second, IdleInterval: 5 * time.Minute,
	IdleThreshold: 2, ResetBurstWindow: 2 * time.Minute,
}

// startCodexPoller gives a poller that has not polled yet, and a scrape that
// lists the Codex samples served, without the labels OpenTelemetry adds.
func startCodexPoller(t *testing.T, client *codexClient) (*codexPoller, func() []string) {
	t.Helper()
	registry := promclient.NewRegistry()
	exporter, err := prometheus.New(prometheus.WithRegisterer(registry))
	if err != nil {
		t.Fatal(err)
	}
	provider := metric.NewMeterProvider(metric.WithReader(exporter))
	t.Cleanup(func() {
		if err := provider.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	p, err := newCodexPoller(client, codexPace, provider.Meter("claude-usage-exporter"))
	if err != nil {
		t.Fatal(err)
	}
	scopeLabels := strings.NewReplacer(
		`,otel_scope_name="claude-usage-exporter",otel_scope_schema_url="",otel_scope_version=""`, "")
	return p, func() []string {
		response := httptest.NewRecorder()
		promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).
			ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		var samples []string
		for _, line := range strings.Split(response.Body.String(), "\n") {
			if strings.HasPrefix(line, "codex_") {
				samples = append(samples, scopeLabels.Replace(line))
			}
		}
		return samples
	}
}

func requireSamples(t *testing.T, when string, got []string, want ...string) {
	t.Helper()
	if g, w := strings.Join(got, "\n"), strings.Join(want, "\n"); g != w {
		t.Errorf("%s: scraped\n%s\nwant\n%s", when, g, w)
	}
}

const (
	codexIntervalActive = `codex_usage_poll_interval_seconds{account="alice"} 30`
	codexLastSuccess    = `codex_usage_poll_last_success_seconds{account="alice"} 1.8e+09`
	codexSignedIn       = `codex_usage_sign_in_needed{account="alice"} 0`
	codexSignInNeeded   = `codex_usage_sign_in_needed{account="alice"} 1`
	codexOnePollError   = `codex_usage_poll_errors_total{account="alice"} 1`

	codexWeeklyUtil  = `codex_usage_limit_utilization_percent{account="alice",limit="codex",limit_name="codex",window="7d"} 12`
	codexWeeklyReset = `codex_usage_limit_reset_seconds{account="alice",limit="codex",limit_name="codex",window="7d"} 1.9e+09`
	codexModelUtil   = `codex_usage_limit_utilization_percent{account="alice",limit="example_model",limit_name="Example Model",window="5h"} 0`
	codexModelReset  = `codex_usage_limit_reset_seconds{account="alice",limit="example_model",limit_name="Example Model",window="5h"} 1.9e+09`

	codexWeeklyWindow = `{"used_percent":12,"limit_window_seconds":604800,"reset_at":1900000000}`
	codexModelLimit   = `{"limit_name":"Example Model","metered_feature":"example_model",
		"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_at":1900000000}}}`
)

func atFixedTime() time.Time { return time.Unix(1800000000, 0) }

func TestCodexScrapeCarriesOnlyTheWindowsLastReported(t *testing.T) {
	openAI, client := signedInCodex(t, time.Now().Add(time.Hour))
	p, scrape := startCodexPoller(t, client)
	p.now = atFixedTime

	requireSamples(t, "before the first poll", scrape(), codexIntervalActive)

	for _, step := range []struct {
		name, quota string
		want        []string
	}{
		{"two limits", `{"rate_limit":{"primary_window":` + codexWeeklyWindow + `},"additional_rate_limits":[` + codexModelLimit + `]}`,
			[]string{codexWeeklyReset, codexModelReset, codexWeeklyUtil, codexModelUtil}},
		{"main limit gone", `{"rate_limit":null,"additional_rate_limits":[` + codexModelLimit + `]}`,
			[]string{codexModelReset, codexModelUtil}},
		{"main limit back", `{"rate_limit":{"primary_window":null,"secondary_window":` + codexWeeklyWindow + `}}`,
			[]string{codexWeeklyReset, codexWeeklyUtil}},
		{"no reset time", `{"rate_limit":{"primary_window":{"used_percent":12,"limit_window_seconds":604800}}}`,
			[]string{codexWeeklyUtil}},
		{"no limits", `{}`, nil},
	} {
		openAI.quota = step.quota
		p.poll()
		requireSamples(t, step.name, scrape(),
			append(step.want, codexIntervalActive, codexLastSuccess, codexSignedIn)...)
	}
}

func TestCodexScrapeTellsAMissingSignInFromAFailedPoll(t *testing.T) {
	openAI, client := signedInCodex(t, time.Now().Add(time.Hour))
	signedIn := openAI.current
	client.logins = codexLoginStore{t.TempDir()}
	p, scrape := startCodexPoller(t, client)
	p.now = atFixedTime

	p.poll()
	requireSamples(t, "never signed in", scrape(), codexIntervalActive, codexSignInNeeded)

	if err := client.logins.save("alice", signedIn); err != nil {
		t.Fatal(err)
	}
	openAI.refusedPath, openAI.refusedStatus = usagePath, 503
	p.poll()
	requireSamples(t, "OpenAI unavailable", scrape(), codexOnePollError, codexIntervalActive, codexSignedIn)

	openAI.refusedPath = ""
	p.poll()
	requireSamples(t, "signed in", scrape(), codexWeeklyReset, codexWeeklyUtil,
		codexOnePollError, codexIntervalActive, codexLastSuccess, codexSignedIn)

	openAI.current.AccessToken = "revoked"
	openAI.refusedRenewal = `{"error":{"code":"refresh_token_invalidated"}}`
	p.poll()
	requireSamples(t, "login revoked", scrape(), codexWeeklyReset, codexWeeklyUtil,
		codexOnePollError, codexIntervalActive, codexLastSuccess, codexSignInNeeded)
}

func TestCodexPollIntervalFollowsUse(t *testing.T) {
	openAI, client := signedInCodex(t, time.Now().Add(time.Hour))
	p, scrape := startCodexPoller(t, client)
	quota := func(percent, resetAt string) string {
		return `{"rate_limit":{"primary_window":{"used_percent":` + percent +
			`,"limit_window_seconds":604800,"reset_at":` + resetAt + `}}}`
	}
	p.now = func() time.Time { return time.Unix(1899990000, 0) }

	for _, step := range []struct {
		name, quota, wantSeconds string
	}{
		{"first reading", quota("12", "1900000000"), "30"},
		{"unchanged once", quota("12", "1900000000"), "30"},
		{"unchanged, though its reset time moved", quota("12", "1900000001"), "60"},
		{"still unchanged", quota("12", "1900000001"), "120"},
		{"used", quota("13", "1900000001"), "30"},
		{"reset is near", quota("13", "1899990060"), "30"},
		{"reset is near", quota("13", "1899990060"), "30"},
		{"reset is near", quota("13", "1899990060"), "30"},
	} {
		openAI.quota = step.quota
		p.poll()
		want := `codex_usage_poll_interval_seconds{account="alice"} ` + step.wantSeconds
		if got := strings.Join(scrape(), "\n"); !strings.Contains(got, want+"\n") {
			t.Errorf("%s: scraped\n%s\nwant %s", step.name, got, want)
		}
	}
}

func TestDescribeWindow(t *testing.T) {
	for window, want := range map[time.Duration]string{
		7 * 24 * time.Hour: "7d", 24 * time.Hour: "1d", 5 * time.Hour: "5h",
		90 * time.Minute: "90m", 61 * time.Second: "61s", 0: "0s",
	} {
		if got := describeWindow(window); got != want {
			t.Errorf("%v: got %q, want %q", window, got, want)
		}
	}
}
