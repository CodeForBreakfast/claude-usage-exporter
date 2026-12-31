package main

import (
	"context"
	"log"
	"math"
	"math/rand/v2"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	burnThreshold = 30 * time.Minute

	firstRetryWait = 3 * time.Minute
	// longestRetryWait must stay below the range of the ClaudeUsagePollErrors
	// alert, or the alert misses an account that keeps failing.
	longestRetryWait = 15 * time.Minute

	// accountSpread keeps accounts from starting together, or from trying again
	// together once they have been refused together.
	accountSpread = 30 * time.Second
)

type pollerConfig struct {
	ActiveInterval   time.Duration
	IdleInterval     time.Duration
	IdleThreshold    int
	ResetBurstWindow time.Duration
}

// pollPace backs off while an account is idle, and snaps back when it is used
// or one of its windows is about to reset. While polls fail it waits longer.
type pollPace struct {
	cfg            pollerConfig
	interval       time.Duration
	unchangedCount int

	// These are zero unless the last poll failed.
	retryWait     time.Duration
	requestedWait time.Duration
	retrySpread   time.Duration
}

func newPollPace(cfg pollerConfig) pollPace {
	return pollPace{cfg: cfg, interval: cfg.ActiveInterval}
}

func (p *pollPace) resetIsNear(resetsAt, now time.Time) bool {
	d := resetsAt.Sub(now)
	return d > 0 && d < p.cfg.ResetBurstWindow
}

func (p *pollPace) wait() time.Duration {
	return max(p.interval, p.retryWait, p.requestedWait) + p.retrySpread
}

func (p *pollPace) failed(err error) {
	p.retryWait = min(max(p.retryWait*2, firstRetryWait), longestRetryWait)
	p.requestedWait = requestedWait(err)
	p.retrySpread = rand.N(accountSpread).Truncate(time.Second)
}

func (p *pollPace) stopRetryWait() {
	p.retryWait, p.requestedWait, p.retrySpread = 0, 0, 0
}

func (p *pollPace) succeeded(active bool) {
	p.stopRetryWait()
	if active {
		p.unchangedCount = 0
		p.interval = p.cfg.ActiveInterval
		return
	}
	p.unchangedCount++
	if p.unchangedCount >= p.cfg.IdleThreshold {
		p.interval = min(p.interval*2, p.cfg.IdleInterval)
	}
}

func pollForever(delay time.Duration, poll func(), wait func() time.Duration) {
	time.Sleep(delay)
	for {
		poll()
		time.Sleep(wait())
	}
}

func startDelay(account, accounts int) time.Duration {
	return accountSpread * time.Duration(account) / time.Duration(accounts)
}

// windowReading is one usage window as the last successful poll reported it.
// resetsAt is zero when the reply gave no readable reset time.
type windowReading struct {
	utilization float64
	resetsAt    time.Time
}

func readWindow(w *usageWindow) *windowReading {
	if w == nil {
		return nil
	}
	reading := &windowReading{utilization: clamp(w.Utilization)}
	if t, err := time.Parse(time.RFC3339, w.ResetsAt); err == nil {
		reading.resetsAt = t
	}
	return reading
}

type accountPoller struct {
	acc         Account
	pace        pollPace
	prevSession float64
	prevWeekly  float64
	mu          sync.Mutex
	session     *windowReading
	weekly      *windowReading

	recentErrors int // rolling error count for health penalty

	// instruments
	sessionUtil    metric.Float64ObservableGauge
	weeklyUtil     metric.Float64ObservableGauge
	sessionReset   metric.Float64ObservableGauge
	weeklyReset    metric.Float64ObservableGauge
	lastSuccess    metric.Float64Gauge
	pollInterval   metric.Float64Gauge
	pollErrors     metric.Int64Counter
	recommendScore metric.Float64Gauge
}

func newAccountPoller(acc Account, cfg pollerConfig, meter metric.Meter) (*accountPoller, error) {
	sessionUtil, err := meter.Float64ObservableGauge("claude.usage.session.utilization",
		metric.WithDescription("Claude.ai 5-hour session window utilization (0–100)"),
		metric.WithUnit("%"))
	if err != nil {
		return nil, err
	}

	weeklyUtil, err := meter.Float64ObservableGauge("claude.usage.weekly.utilization",
		metric.WithDescription("Claude.ai 7-day weekly utilization (0–100)"),
		metric.WithUnit("%"))
	if err != nil {
		return nil, err
	}

	sessionReset, err := meter.Float64ObservableGauge("claude.usage.session.reset",
		metric.WithDescription("Unix timestamp when the 5-hour session window resets"),
		metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}

	weeklyReset, err := meter.Float64ObservableGauge("claude.usage.weekly.reset",
		metric.WithDescription("Unix timestamp when the 7-day weekly limit resets"),
		metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}

	lastSuccess, err := meter.Float64Gauge("claude.usage.poll.last_success",
		metric.WithDescription("Unix timestamp of the last successful poll"),
		metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}

	pollInterval, err := meter.Float64Gauge("claude.usage.poll.interval",
		metric.WithDescription("Current adaptive poll interval in seconds"),
		metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}

	pollErrors, err := meter.Int64Counter("claude.usage.poll.errors",
		metric.WithDescription("Total number of failed polls per account"))
	if err != nil {
		return nil, err
	}

	recommendScore, err := meter.Float64Gauge("claude.usage.recommendation.score",
		metric.WithDescription("Account recommendation score: higher means prefer this account"))
	if err != nil {
		return nil, err
	}

	p := &accountPoller{
		acc:            acc,
		pace:           newPollPace(cfg),
		sessionUtil:    sessionUtil,
		weeklyUtil:     weeklyUtil,
		sessionReset:   sessionReset,
		weeklyReset:    weeklyReset,
		lastSuccess:    lastSuccess,
		pollInterval:   pollInterval,
		pollErrors:     pollErrors,
		recommendScore: recommendScore,
	}
	// Observed, because a synchronous gauge goes on exporting a window that
	// Claude has stopped reporting.
	if _, err := meter.RegisterCallback(p.observeWindows,
		sessionUtil, weeklyUtil, sessionReset, weeklyReset); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *accountPoller) attributes() metric.MeasurementOption {
	return metric.WithAttributes(
		attribute.String("account", p.acc.Name),
		attribute.String("org_id", p.acc.OrgID),
	)
}

func (p *accountPoller) observeWindows(_ context.Context, o metric.Observer) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	attrs := p.attributes()
	observe := func(reading *windowReading, utilization, reset metric.Float64ObservableGauge) {
		if reading == nil {
			return
		}
		o.ObserveFloat64(utilization, reading.utilization, attrs)
		if !reading.resetsAt.IsZero() {
			o.ObserveFloat64(reset, float64(reading.resetsAt.Unix()), attrs)
		}
	}
	observe(p.session, p.sessionUtil, p.sessionReset)
	observe(p.weekly, p.weeklyUtil, p.weeklyReset)
	return nil
}

func (p *accountPoller) run(delay time.Duration) {
	pollForever(delay, p.doPoll, func() time.Duration {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.pace.wait()
	})
}

func (p *accountPoller) doPoll() {
	ctx := context.Background()
	attrs := p.attributes()

	usage, err := fetchUsage(p.acc)
	if err != nil {
		p.pollErrors.Add(ctx, 1, attrs)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.recentErrors++
		p.pace.failed(err)
		p.pollInterval.Record(ctx, p.pace.wait().Seconds(), attrs)
		log.Printf("[%s] poll error: %s next=%s", p.acc.Name, describePollFailure(err), p.pace.wait())
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.recentErrors = 0

	var sessionU, weeklyU float64
	var timeToSessionReset, timeToWeeklyReset time.Duration
	now := time.Now()
	burstNeeded := false

	timeToReset := func(reading *windowReading) time.Duration {
		if reading.resetsAt.IsZero() {
			return 0
		}
		if p.pace.resetIsNear(reading.resetsAt, now) {
			burstNeeded = true
		}
		return reading.resetsAt.Sub(now)
	}

	p.session = readWindow(usage.FiveHour)
	if p.session != nil {
		sessionU = p.session.utilization
		timeToSessionReset = timeToReset(p.session)
	}

	p.weekly = readWindow(usage.SevenDay)
	if p.weekly != nil {
		weeklyU = p.weekly.utilization
		timeToWeeklyReset = timeToReset(p.weekly)
	}

	p.lastSuccess.Record(ctx, float64(now.Unix()), attrs)

	changed := sessionU != p.prevSession || weeklyU != p.prevWeekly
	p.prevSession = sessionU
	p.prevWeekly = weeklyU
	p.pace.succeeded(burstNeeded || changed)

	p.pollInterval.Record(ctx, p.pace.wait().Seconds(), attrs)

	// Recommendation score computation.
	score := computeRecommendationScore(sessionU, weeklyU, timeToSessionReset, timeToWeeklyReset, p.recentErrors)
	p.recommendScore.Record(ctx, score, attrs)

	log.Printf("[%s] session=%.1f%% weekly=%.1f%% score=%.1f next=%s",
		p.acc.Name, sessionU, weeklyU, score, p.pace.wait())
}

// computeRecommendationScore returns a priority score for an account.
// Higher score = prefer this account. Burn-phase accounts (near reset with
// remaining headroom) get score > 1000 to ensure they're used before the
// window resets. Exhausted accounts get -1.
func computeRecommendationScore(sessionU, weeklyU float64, timeToSession, timeToWeekly time.Duration, recentErrors int) float64 {
	sessionHeadroom := 100 - sessionU
	weeklyHeadroom := 100 - weeklyU
	effectiveHeadroom := math.Min(sessionHeadroom, weeklyHeadroom)

	if effectiveHeadroom <= 0 {
		return -1 // exhausted
	}

	var score float64

	// Burn phase: account resets soon and still has headroom — prioritise burning it.
	switch {
	case timeToSession > 0 && timeToSession < burnThreshold && sessionHeadroom > 0:
		score = 1000 + sessionHeadroom
	case timeToWeekly > 0 && timeToWeekly < burnThreshold && weeklyHeadroom > 0:
		score = 1000 + weeklyHeadroom
	default:
		score = effectiveHeadroom
		// Freshness bonus: mild tie-breaker favouring accounts with more time until reset.
		// Range 0–10 points. 18000s = 5 hours (session window).
		if timeToSession > 0 {
			score += math.Min(timeToSession.Seconds()/18000, 1.0) * 10
		}
	}

	// Health penalty: halve score if recent poll errors.
	if recentErrors > 0 {
		score *= 0.5
	}

	return score
}

func clamp(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}
