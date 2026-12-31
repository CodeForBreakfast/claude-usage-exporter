package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

func TestPrometheusExposition(t *testing.T) {
	ctx := context.Background()
	provider, err := setupOTel(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := provider.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})

	p, err := newAccountPoller(Account{Name: "example", OrgID: "example-org"}, pollerConfig{}, provider.Meter("claude-usage-exporter"))
	if err != nil {
		t.Fatal(err)
	}
	attrs := metric.WithAttributes(
		attribute.String("account", "example"),
		attribute.String("org_id", "example-org"),
	)
	p.session = &windowReading{utilization: 1, resetsAt: time.Unix(3, 0)}
	p.weekly = &windowReading{utilization: 2, resetsAt: time.Unix(4, 0)}
	p.lastSuccess.Record(ctx, 5, attrs)
	p.pollInterval.Record(ctx, 6, attrs)
	p.pollErrors.Add(ctx, 7, attrs)
	p.recommendScore.Record(ctx, 8, attrs)

	response := httptest.NewRecorder()
	promhttp.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	var served []string
	for _, line := range strings.Split(response.Body.String(), "\n") {
		if isClaudeMetricLine(line) {
			served = append(served, line)
		}
	}

	if got := strings.Join(served, "\n"); got != wantExposition {
		t.Errorf("served metrics:\n%s\nwant:\n%s", got, wantExposition)
	}
}

func isClaudeMetricLine(line string) bool {
	for _, prefix := range []string{"claude_", "# HELP claude_", "# TYPE claude_"} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

const wantExposition = `# HELP claude_usage_poll_errors_total Total number of failed polls per account
# TYPE claude_usage_poll_errors_total counter
claude_usage_poll_errors_total{account="example",org_id="example-org",otel_scope_name="claude-usage-exporter",otel_scope_schema_url="",otel_scope_version=""} 7
# HELP claude_usage_poll_interval_seconds Current adaptive poll interval in seconds
# TYPE claude_usage_poll_interval_seconds gauge
claude_usage_poll_interval_seconds{account="example",org_id="example-org",otel_scope_name="claude-usage-exporter",otel_scope_schema_url="",otel_scope_version=""} 6
# HELP claude_usage_poll_last_success_seconds Unix timestamp of the last successful poll
# TYPE claude_usage_poll_last_success_seconds gauge
claude_usage_poll_last_success_seconds{account="example",org_id="example-org",otel_scope_name="claude-usage-exporter",otel_scope_schema_url="",otel_scope_version=""} 5
# HELP claude_usage_recommendation_score Account recommendation score: higher means prefer this account
# TYPE claude_usage_recommendation_score gauge
claude_usage_recommendation_score{account="example",org_id="example-org",otel_scope_name="claude-usage-exporter",otel_scope_schema_url="",otel_scope_version=""} 8
# HELP claude_usage_session_reset_seconds Unix timestamp when the 5-hour session window resets
# TYPE claude_usage_session_reset_seconds gauge
claude_usage_session_reset_seconds{account="example",org_id="example-org",otel_scope_name="claude-usage-exporter",otel_scope_schema_url="",otel_scope_version=""} 3
# HELP claude_usage_session_utilization_percent Claude.ai 5-hour session window utilization (0–100)
# TYPE claude_usage_session_utilization_percent gauge
claude_usage_session_utilization_percent{account="example",org_id="example-org",otel_scope_name="claude-usage-exporter",otel_scope_schema_url="",otel_scope_version=""} 1
# HELP claude_usage_weekly_reset_seconds Unix timestamp when the 7-day weekly limit resets
# TYPE claude_usage_weekly_reset_seconds gauge
claude_usage_weekly_reset_seconds{account="example",org_id="example-org",otel_scope_name="claude-usage-exporter",otel_scope_schema_url="",otel_scope_version=""} 4
# HELP claude_usage_weekly_utilization_percent Claude.ai 7-day weekly utilization (0–100)
# TYPE claude_usage_weekly_utilization_percent gauge
claude_usage_weekly_utilization_percent{account="example",org_id="example-org",otel_scope_name="claude-usage-exporter",otel_scope_schema_url="",otel_scope_version=""} 2`
