package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAccounts(t *testing.T) {
	missing := func(t *testing.T) string { return filepath.Join(t.TempDir(), "accounts.yaml") }
	holding := func(content string) func(*testing.T) string {
		return func(t *testing.T) string {
			path := missing(t)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}
	}
	for _, tt := range []struct {
		name    string
		file    func(*testing.T) string
		codex   string
		claude  int
		wantErr string
	}{
		{name: "Codex only, no file", file: missing, codex: "personal"},
		{name: "Codex only, empty file", file: holding(""), codex: "personal"},
		{name: "Codex only, only comments", file: holding("# none yet\n"), codex: "personal"},
		{name: "Claude only", file: holding("accounts:\n  - name: work\n"), claude: 1},
		{name: "neither, no file", file: missing, wantErr: "no accounts configured"},
		{name: "neither, empty file", file: holding(""), wantErr: "no accounts configured"},
		{name: "neither, only comments", file: holding("# none yet\n"), wantErr: "no accounts configured"},
		{name: "malformed file", file: holding("accounts: ["), codex: "personal", wantErr: "yaml:"},
		{name: "unreadable path", file: func(t *testing.T) string { return t.TempDir() }, codex: "personal", wantErr: "is a directory"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CODEX_ACCOUNTS", tt.codex)

			cfg, codex, err := loadAccounts(tt.file(t))

			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("got error %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.Accounts) != tt.claude {
				t.Errorf("got %d Claude accounts, want %d", len(cfg.Accounts), tt.claude)
			}
			if got := strings.Join(codex.Accounts, ","); got != tt.codex {
				t.Errorf("got Codex accounts %q, want %q", got, tt.codex)
			}
			if cfg.ListenAddr != ":9091" {
				t.Errorf("got listen address %q, want the default", cfg.ListenAddr)
			}
		})
	}
}
