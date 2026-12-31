package main

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	testSessionKey = "example-session-key"
	replyBodyText  = "text-from-the-reply-body"
)

func refuse(status int, headers map[string]string, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for name, value := range headers {
			w.Header().Set(name, value)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func succeed(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
}

var (
	refusedByChallenge = refuse(http.StatusForbidden,
		map[string]string{"Cf-Mitigated": "challenge", "Content-Type": "text/html; charset=UTF-8"}, replyBodyText)
	refusedByService = refuse(http.StatusForbidden,
		map[string]string{"Content-Type": "application/json"}, `{"error":{"message":"`+replyBodyText+`"}}`)
	refusedByCloudflareError = refuse(http.StatusForbidden,
		map[string]string{"Content-Type": "application/json; charset=utf-8"},
		`{"title":"`+replyBodyText+`","cloudflare_error":true}`)
	refusedByUnknown = refuse(http.StatusBadGateway,
		map[string]string{"Content-Type": "text/html"}, replyBodyText)
)

func refusedWithRetryAfter(value string) http.HandlerFunc {
	return refuse(http.StatusTooManyRequests, map[string]string{"Retry-After": value}, "")
}

// polledAccount is an account of either provider whose service is a stand-in.
type polledAccount struct {
	reply  http.HandlerFunc
	usage  string
	poll   func()
	scrape func() string
	secret string
}

var scrapedInterval = regexp.MustCompile(`(?m)^(?:claude|codex)_usage_poll_interval_seconds\{.*\} (\S+)$`)

func (a *polledAccount) interval(t *testing.T) time.Duration {
	t.Helper()
	match := scrapedInterval.FindStringSubmatch(a.scrape())
	if match == nil {
		t.Fatal("no poll interval was scraped")
	}
	interval, err := time.ParseDuration(match[1] + "s")
	if err != nil {
		t.Fatal(err)
	}
	return interval
}

func forEachProvider(t *testing.T, cfg pollerConfig, test func(t *testing.T, account *polledAccount)) {
	serve := func(t *testing.T, account *polledAccount) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			account.reply(w, r)
		}))
		t.Cleanup(server.Close)
		return server
	}
	t.Run("Claude", func(t *testing.T) {
		account := &polledAccount{secret: testSessionKey, usage: `{"five_hour":{"utilization":10}}`}
		sendClaudeRequestsTo(t, serve(t, account))
		meter, registry := startMeter(t)
		p, err := newAccountPoller(
			Account{Name: "example", OrgID: "example-org", SessionKey: testSessionKey}, cfg, meter)
		if err != nil {
			t.Fatal(err)
		}
		account.poll = p.doPoll
		account.scrape = func() string { return scrapeMetrics(registry) }
		test(t, account)
	})
	t.Run("Codex", func(t *testing.T) {
		openAI, client := signedInCodex(t, time.Now().Add(time.Hour))
		account := &polledAccount{secret: openAI.current.AccessToken, usage: openAI.quota}
		client.backend = serve(t, account).URL
		meter, registry := startMeter(t)
		p, err := newCodexPoller(client, cfg, meter)
		if err != nil {
			t.Fatal(err)
		}
		account.poll = p.poll
		account.scrape = func() string { return scrapeMetrics(registry) }
		test(t, account)
	})
}

func logged(t *testing.T, action func()) string {
	t.Helper()
	var output bytes.Buffer
	original := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(original)
	action()
	return output.String()
}

func TestFailedPollsWaitLongerUntilOneSucceeds(t *testing.T) {
	forEachProvider(t, codexPace, func(t *testing.T, account *polledAccount) {
		for i, step := range []struct {
			reply http.HandlerFunc
			want  time.Duration
		}{
			{refusedByChallenge, 3 * time.Minute},
			{refusedByService, 5 * time.Minute},
			{refusedByUnknown, 5 * time.Minute},
			{refusedByChallenge, 5 * time.Minute},
			{succeed(account.usage), codexPace.ActiveInterval},
			{refusedByChallenge, 3 * time.Minute},
			{succeed("not JSON"), 5 * time.Minute},
		} {
			account.reply = step.reply
			account.poll()
			longest := step.want + accountSpread
			if step.want == codexPace.ActiveInterval {
				longest = step.want
			}
			if got := account.interval(t); got < step.want || got > longest {
				t.Errorf("poll %d: the next poll waits %v, want %v to %v", i+1, got, step.want, longest)
			}
		}
	})
}

func TestFailedPollNeverShortensTheInterval(t *testing.T) {
	slow := pollerConfig{ActiveInterval: 40 * time.Minute, IdleInterval: 40 * time.Minute, IdleThreshold: 3}
	forEachProvider(t, slow, func(t *testing.T, account *polledAccount) {
		account.reply = refusedByChallenge
		account.poll()
		if got := account.interval(t); got < slow.ActiveInterval {
			t.Errorf("the next poll waits %v, want at least %v", got, slow.ActiveInterval)
		}
	})
}

func TestWaitAskedForByTheServiceIsHonoured(t *testing.T) {
	inAnHour := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	forEachProvider(t, codexPace, func(t *testing.T, account *polledAccount) {
		for _, tt := range []struct {
			name, retryAfter string
			min, max         time.Duration
		}{
			{"seconds", "3600", time.Hour, time.Hour},
			{"a date", inAnHour, 59 * time.Minute, time.Hour},
			{"less than our own wait", "5", 3 * time.Minute, 3 * time.Minute},
			{"a date in the past", "Thu, 01 Jan 2015 00:00:00 GMT", 3 * time.Minute, 3 * time.Minute},
			{"unreadable", "soon", 3 * time.Minute, 3 * time.Minute},
			{"absurdly long", "99999999999999", 24 * time.Hour, 24 * time.Hour},
			{"a little more than our longest wait", "600", 10 * time.Minute, 10 * time.Minute},
		} {
			account.reply = refusedWithRetryAfter(tt.retryAfter)
			account.poll()
			if got := account.interval(t); got < tt.min || got > tt.max+accountSpread {
				t.Errorf("%s: the next poll waits %v, want %v to %v", tt.name, got, tt.min, tt.max+accountSpread)
			}
			account.reply = succeed(account.usage)
			account.poll()
			if got := account.interval(t); got > codexPace.IdleInterval {
				t.Errorf("%s: still waits %v after a success", tt.name, got)
			}
		}
	})
}

func TestFailedPollLogSaysWhoRefusedIt(t *testing.T) {
	const (
		challenge = "a Cloudflare challenge in front of the service"
		service   = "the service itself"
	)
	forEachProvider(t, codexPace, func(t *testing.T, account *polledAccount) {
		for _, tt := range []struct {
			name     string
			reply    http.HandlerFunc
			want     []string
			dontWant []string
		}{
			{"challenge", refusedByChallenge, []string{"HTTP 403", challenge, "next=3m"}, []string{service}},
			{"service", refusedByService, []string{"HTTP 403", service, "next=5m"}, []string{challenge}},
			{"neither", refusedByUnknown, []string{"HTTP 502", "next=5m"}, []string{challenge, service}},
			{"Cloudflare error", refusedByCloudflareError, []string{"HTTP 403", "a Cloudflare error", "next=5m"},
				[]string{challenge, service}},
		} {
			account.reply = tt.reply
			line := logged(t, account.poll)
			for _, want := range tt.want {
				if !strings.Contains(line, want) {
					t.Errorf("%s: logged %q, want it to say %q", tt.name, line, want)
				}
			}
			for _, unwanted := range append(tt.dontWant, account.secret, replyBodyText) {
				if strings.Contains(line, unwanted) {
					t.Errorf("%s: logged %q, which must not say %q", tt.name, line, unwanted)
				}
			}
		}
	})
}

// refusingTransport refuses every request, and ends the poller that sent the
// last one.
type refusingTransport struct {
	started  time.Time
	sentAt   []time.Duration
	requests int
}

func (r *refusingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.sentAt = append(r.sentAt, time.Since(r.started))
	if len(r.sentAt) == r.requests {
		runtime.Goexit()
	}
	response := httptest.NewRecorder()
	refusedByChallenge(response, req)
	return response.Result(), nil
}

func TestRefusedPollersAskLessAndLess(t *testing.T) {
	requireLongerWaits := func(t *testing.T, client *http.Client, run func(time.Duration)) {
		original := client.Transport
		t.Cleanup(func() { client.Transport = original })
		synctest.Test(t, func(t *testing.T) {
			transport := &refusingTransport{started: time.Now(), requests: 5}
			client.Transport = transport
			go run(10 * time.Second)
			time.Sleep(2 * time.Hour)
			synctest.Wait()
			if len(transport.sentAt) != transport.requests {
				t.Fatalf("sent %d requests, want %d", len(transport.sentAt), transport.requests)
			}
			if first := transport.sentAt[0]; first != 10*time.Second {
				t.Errorf("first asked after %v, want 10s", first)
			}
			for i, want := range []time.Duration{3 * time.Minute, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
				if got := transport.sentAt[i+1] - transport.sentAt[i]; got < want || got >= want+accountSpread {
					t.Errorf("wait %d: got %v, want %v and up to %v more", i+1, got, want, accountSpread)
				}
			}
		})
	}
	t.Run("Claude", func(t *testing.T) {
		meter, _ := startMeter(t)
		p, err := newAccountPoller(Account{Name: "example", OrgID: "example-org"}, codexPace, meter)
		if err != nil {
			t.Fatal(err)
		}
		requireLongerWaits(t, httpClient, p.run)
	})
	t.Run("Codex", func(t *testing.T) {
		_, client := signedInCodex(t, time.Now().Add(time.Hour))
		p, _ := startCodexPoller(t, client)
		requireLongerWaits(t, codexHTTPClient, p.run)
	})
}

func TestAccountsStartApart(t *testing.T) {
	var got []time.Duration
	for i := range 3 {
		got = append(got, startDelay(i, 3))
	}
	if want := []time.Duration{0, 10 * time.Second, 20 * time.Second}; !slices.Equal(got, want) {
		t.Errorf("accounts start after %v, want %v", got, want)
	}
}

func TestAccountsRefusedTogetherTryAgainApart(t *testing.T) {
	waits := map[time.Duration]bool{}
	for range 50 {
		pace := newPollPace(codexPace)
		pace.failed(httpRefusal{retryAfter: time.Hour})
		waits[pace.wait()] = true
	}
	if len(waits) < 2 {
		t.Error("every account waits equally long")
	}
}
