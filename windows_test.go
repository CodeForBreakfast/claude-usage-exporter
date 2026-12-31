package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

type redirectTo struct{ target *url.URL }

func (r redirectTo) RoundTrip(req *http.Request) (*http.Response, error) {
	redirected := req.Clone(req.Context())
	redirected.URL.Scheme, redirected.URL.Host = r.target.Scheme, r.target.Host
	return http.DefaultTransport.RoundTrip(redirected)
}

func serveClaudeUsage(t *testing.T, reply *string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(*reply))
	}))
	t.Cleanup(server.Close)
	sendClaudeRequestsTo(t, server)
}

func sendClaudeRequestsTo(t *testing.T, server *httptest.Server) {
	t.Helper()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	original := httpClient.Transport
	httpClient.Transport = redirectTo{target}
	t.Cleanup(func() { httpClient.Transport = original })
}

// startMeter gives a meter and the registry that serves its metrics.
func startMeter(t *testing.T) (metric.Meter, *promclient.Registry) {
	t.Helper()
	registry := promclient.NewRegistry()
	exporter, err := prometheus.New(prometheus.WithRegisterer(registry))
	if err != nil {
		t.Fatal(err)
	}
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter))
	t.Cleanup(func() {
		if err := provider.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return provider.Meter("claude-usage-exporter"), registry
}

func scrapeMetrics(registry *promclient.Registry) string {
	response := httptest.NewRecorder()
	promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).
		ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return response.Body.String()
}

func windowMetricsScraped(registry *promclient.Registry) []string {
	var names []string
	for _, line := range strings.Split(scrapeMetrics(registry), "\n") {
		name, _, _ := strings.Cut(line, "{")
		for _, window := range []string{"claude_usage_session_", "claude_usage_weekly_"} {
			if strings.HasPrefix(name, window) {
				names = append(names, name)
			}
		}
	}
	return names
}

func TestScrapeCarriesOnlyTheWindowsLastReported(t *testing.T) {
	const (
		session = `"five_hour":{"utilization":10,"resets_at":"2030-01-01T05:00:00Z"}`
		weekly  = `"seven_day":{"utilization":20,"resets_at":"2030-01-07T00:00:00Z"}`
	)
	sessionMetrics := []string{"claude_usage_session_reset_seconds", "claude_usage_session_utilization_percent"}
	weeklyMetrics := []string{"claude_usage_weekly_reset_seconds", "claude_usage_weekly_utilization_percent"}
	bothMetrics := slices.Concat(sessionMetrics, weeklyMetrics)

	meter, registry := startMeter(t)
	var reply string
	serveClaudeUsage(t, &reply)
	p, err := newAccountPoller(Account{Name: "example", OrgID: "example-org"}, pollerConfig{}, meter)
	if err != nil {
		t.Fatal(err)
	}

	for _, step := range []struct {
		name  string
		reply string
		want  []string
	}{
		{"both windows", "{" + session + "," + weekly + "}", bothMetrics},
		{"5-hour window dropped", "{" + weekly + "}", weeklyMetrics},
		{"5-hour window back", "{" + session + "," + weekly + "}", bothMetrics},
		{"weekly window null", "{" + session + `,"seven_day":null}`, sessionMetrics},
		{"no windows", "{}", nil},
	} {
		reply = step.reply
		p.doPoll()
		if got := windowMetricsScraped(registry); !slices.Equal(got, step.want) {
			t.Errorf("%s: scraped %v, want %v", step.name, got, step.want)
		}
	}
}
