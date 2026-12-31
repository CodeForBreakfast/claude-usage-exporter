package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type codexPoller struct {
	client *codexClient
	now    func() time.Time

	mu          sync.Mutex
	pace        pollPace
	readings    []codexReading
	lastSuccess time.Time
	// needsSignIn is nil until the first poll has found out.
	needsSignIn *bool

	utilization      metric.Float64ObservableGauge
	reset            metric.Float64ObservableGauge
	lastSuccessGauge metric.Float64ObservableGauge
	pollInterval     metric.Float64ObservableGauge
	signInNeeded     metric.Int64ObservableGauge
	pollErrors       metric.Int64Counter
}

func newCodexPoller(client *codexClient, cfg pollerConfig, meter metric.Meter) (*codexPoller, error) {
	utilization, err := meter.Float64ObservableGauge("codex.usage.limit.utilization",
		metric.WithDescription("Percentage of a Codex usage limit used in its current window (0–100)"),
		metric.WithUnit("%"))
	if err != nil {
		return nil, err
	}

	reset, err := meter.Float64ObservableGauge("codex.usage.limit.reset",
		metric.WithDescription("Unix timestamp when the window of a Codex usage limit resets"),
		metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}

	lastSuccess, err := meter.Float64ObservableGauge("codex.usage.poll.last_success",
		metric.WithDescription("Unix timestamp of the last successful poll"),
		metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}

	pollInterval, err := meter.Float64ObservableGauge("codex.usage.poll.interval",
		metric.WithDescription("Current adaptive poll interval in seconds"),
		metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}

	signInNeeded, err := meter.Int64ObservableGauge("codex.usage.sign_in.needed",
		metric.WithDescription("1 when the account has no login that OpenAI accepts and an operator must sign it in, 0 otherwise"))
	if err != nil {
		return nil, err
	}

	pollErrors, err := meter.Int64Counter("codex.usage.poll.errors",
		metric.WithDescription("Total number of failed polls per account, leaving out those that need a sign-in"))
	if err != nil {
		return nil, err
	}

	p := &codexPoller{
		client:           client,
		now:              time.Now,
		pace:             newPollPace(cfg),
		utilization:      utilization,
		reset:            reset,
		lastSuccessGauge: lastSuccess,
		pollInterval:     pollInterval,
		signInNeeded:     signInNeeded,
		pollErrors:       pollErrors,
	}
	if _, err := meter.RegisterCallback(p.observe,
		utilization, reset, lastSuccess, pollInterval, signInNeeded); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *codexPoller) attributes() metric.MeasurementOption {
	return metric.WithAttributes(attribute.String("account", p.client.account))
}

func (p *codexPoller) observe(_ context.Context, o metric.Observer) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.attributes()
	o.ObserveFloat64(p.pollInterval, p.pace.wait().Seconds(), account)
	if !p.lastSuccess.IsZero() {
		o.ObserveFloat64(p.lastSuccessGauge, float64(p.lastSuccess.Unix()), account)
	}
	if p.needsSignIn != nil {
		var needed int64
		if *p.needsSignIn {
			needed = 1
		}
		o.ObserveInt64(p.signInNeeded, needed, account)
	}
	for _, r := range p.readings {
		window := metric.WithAttributes(
			attribute.String("account", p.client.account),
			attribute.String("limit", r.limitID),
			attribute.String("limit_name", r.limitName),
			attribute.String("window", describeWindow(r.window)),
		)
		o.ObserveFloat64(p.utilization, r.usedPercent, window)
		if !r.resetsAt.IsZero() {
			o.ObserveFloat64(p.reset, float64(r.resetsAt.Unix()), window)
		}
	}
	return nil
}

func (p *codexPoller) run(delay time.Duration) {
	pollForever(delay, p.poll, func() time.Duration {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.pace.wait()
	})
}

func (p *codexPoller) poll() {
	ctx := context.Background()
	readings, err := p.client.readQuota(ctx)

	p.mu.Lock()
	defer p.mu.Unlock()
	needsSignIn := errors.Is(err, errCodexNeedsSignIn)
	p.needsSignIn = &needsSignIn
	switch {
	case needsSignIn:
		// Until the operator signs in, a poll only reads the stored login, so
		// it need not wait longer.
		p.pace.stopRetryWait()
		log.Printf("[%s] %s. Run the %s command", p.client.account, describePollFailure(err), codexSignInCommand)
		return
	case err != nil:
		p.pollErrors.Add(ctx, 1, p.attributes())
		p.pace.failed(err)
		log.Printf("[%s] Codex poll error: %s next=%s", p.client.account, describePollFailure(err), p.pace.wait())
		return
	}

	now := p.now()
	changed := !slices.EqualFunc(readings, p.readings, sameCodexUse)
	resetIsNear := slices.ContainsFunc(readings, func(r codexReading) bool {
		return p.pace.resetIsNear(r.resetsAt, now)
	})
	p.pace.succeeded(changed || resetIsNear)
	p.readings = readings
	p.lastSuccess = now

	log.Printf("[%s] Codex quota: %s next=%s", p.client.account, describeCodexReadings(readings), p.pace.wait())
}

// sameCodexUse ignores the reset time, because an unused window's reset time
// may move with the clock.
func sameCodexUse(a, b codexReading) bool {
	return a.limitID == b.limitID && a.window == b.window && a.usedPercent == b.usedPercent
}

func describeCodexReadings(readings []codexReading) string {
	if len(readings) == 0 {
		return "no limits"
	}
	var parts []string
	for _, r := range readings {
		parts = append(parts, fmt.Sprintf("%s/%s=%.1f%%", r.limitID, describeWindow(r.window), r.usedPercent))
	}
	return strings.Join(parts, " ")
}

// describeWindow writes a duration in the largest unit that keeps it exact.
func describeWindow(d time.Duration) string {
	for _, unit := range []struct {
		name string
		size time.Duration
	}{{"d", 24 * time.Hour}, {"h", time.Hour}, {"m", time.Minute}} {
		if d > 0 && d%unit.size == 0 {
			return fmt.Sprintf("%d%s", d/unit.size, unit.name)
		}
	}
	return fmt.Sprintf("%ds", int64(d.Seconds()))
}
