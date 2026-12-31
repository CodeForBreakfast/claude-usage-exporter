package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/sdk/metric"
	"gopkg.in/yaml.v3"
)

// Account holds credentials for a single Claude.ai account.
type Account struct {
	Name       string `yaml:"name"`
	OrgID      string `yaml:"orgId"`
	SessionKey string `yaml:"sessionKey"`
}

// Config is the top-level configuration.
type Config struct {
	Accounts         []Account     `yaml:"accounts"`
	ActiveInterval   time.Duration `yaml:"activeInterval"`
	IdleInterval     time.Duration `yaml:"idleInterval"`
	IdleThreshold    int           `yaml:"idleThreshold"`
	ResetBurstWindow time.Duration `yaml:"resetBurstWindow"`
	ListenAddr       string        `yaml:"listenAddr"`
}

func loadConfig(path string) (*Config, error) {
	cfg := &Config{
		ActiveInterval:   30 * time.Second,
		IdleInterval:     5 * time.Minute,
		IdleThreshold:    3,
		ResetBurstWindow: 2 * time.Minute,
		ListenAddr:       ":9091",
	}

	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		log.Printf("no accounts file at %s", path)
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// The decoder returns EOF for a file that is empty or only comments.
	if err := yaml.NewDecoder(f).Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return cfg, nil
}

// loadAccounts reads the accounts of both kinds, of which there must be at
// least one.
func loadAccounts(path string) (*Config, codexConfig, error) {
	cfg, err := loadConfig(path)
	if err != nil {
		return nil, codexConfig{}, fmt.Errorf("load config: %w", err)
	}
	codex, err := loadCodexConfig()
	if err != nil {
		return nil, codexConfig{}, fmt.Errorf("load Codex config: %w", err)
	}
	if len(cfg.Accounts) == 0 && len(codex.Accounts) == 0 {
		return nil, codexConfig{}, errors.New("no accounts configured")
	}
	return cfg, codex, nil
}

func setupOTel(ctx context.Context) (*metric.MeterProvider, error) {
	var readers []metric.Reader

	// Prometheus pull exporter — always on.
	promExporter, err := prometheus.New()
	if err != nil {
		return nil, err
	}
	readers = append(readers, promExporter)

	// OTLP push exporter — enabled when OTEL_EXPORTER_OTLP_ENDPOINT is set.
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" {
		otlpExporter, err := otlpmetricgrpc.New(ctx)
		if err != nil {
			return nil, err
		}
		readers = append(readers, metric.NewPeriodicReader(otlpExporter))
		log.Printf("OTLP exporter enabled: %s", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	}

	opts := make([]metric.Option, len(readers))
	for i, r := range readers {
		opts[i] = metric.WithReader(r)
	}
	provider := metric.NewMeterProvider(opts...)
	otel.SetMeterProvider(provider)
	return provider, nil
}

func main() {
	args := os.Args[1:]
	switch {
	case len(args) == 0:
		runExporter()
	case args[0] == codexSignInCommand:
		if err := runCodexSignIn(context.Background(), os.Stdout, codexIssuer, args[1:]); err != nil {
			log.Fatalf("Codex sign-in: %v", err)
		}
	default:
		log.Fatalf("unknown command %q", args[0])
	}
}

func runExporter() {
	configPath := os.Getenv("ACCOUNTS_FILE")
	if configPath == "" {
		configPath = "accounts.yaml"
	}

	cfg, codex, err := loadAccounts(configPath)
	if err != nil {
		log.Fatal(err)
	}

	ctx := context.Background()
	provider, err := setupOTel(ctx)
	if err != nil {
		log.Fatalf("setup otel: %v", err)
	}
	defer func() { _ = provider.Shutdown(ctx) }()

	meter := provider.Meter("claude-usage-exporter")

	pollerCfg := pollerConfig{
		ActiveInterval:   cfg.ActiveInterval,
		IdleInterval:     cfg.IdleInterval,
		IdleThreshold:    cfg.IdleThreshold,
		ResetBurstWindow: cfg.ResetBurstWindow,
	}

	accounts := len(cfg.Accounts) + len(codex.Accounts)
	for i, acc := range cfg.Accounts {
		p, err := newAccountPoller(acc, pollerCfg, meter)
		if err != nil {
			log.Fatalf("create poller for %s: %v", acc.Name, err)
		}
		go p.run(startDelay(i, accounts))
	}
	for i, account := range codex.Accounts {
		p, err := newCodexPoller(&codexClient{
			account: account, logins: codex.Logins, issuer: codexIssuer, backend: codexBackend,
		}, pollerCfg, meter)
		if err != nil {
			log.Fatalf("create poller for %s: %v", account, err)
		}
		go p.run(startDelay(len(cfg.Accounts)+i, accounts))
	}

	listenAddr := cfg.ListenAddr
	if v := os.Getenv("LISTEN_ADDR"); v != "" {
		listenAddr = v
	}

	http.Handle("/metrics", promhttp.Handler())
	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	log.Printf("listening on %s with %d Claude account(s) and %d Codex account(s)",
		listenAddr, len(cfg.Accounts), len(codex.Accounts))
	log.Fatal(http.ListenAndServe(listenAddr, nil))
}
