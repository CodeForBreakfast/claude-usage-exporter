package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

func pollCodex(ctx context.Context, client *codexClient, interval time.Duration) {
	for {
		readings, err := client.readQuota(ctx)
		switch {
		case errors.Is(err, errCodexNeedsSignIn):
			log.Printf("[%s] %v. Run the %s command", client.account, err, codexSignInCommand)
		case err != nil:
			log.Printf("[%s] Codex poll error: %v", client.account, err)
		default:
			log.Printf("[%s] Codex quota: %s", client.account, describeCodexReadings(readings))
		}
		time.Sleep(interval)
	}
}

func describeCodexReadings(readings []codexReading) string {
	if len(readings) == 0 {
		return "no limits"
	}
	var parts []string
	for _, r := range readings {
		parts = append(parts, fmt.Sprintf("%s %s=%.1f%% resets=%s",
			r.limitID, r.window, r.usedPercent, r.resetsAt.UTC().Format(time.RFC3339)))
	}
	return strings.Join(parts, ", ")
}
