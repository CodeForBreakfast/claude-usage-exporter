# claude-usage-exporter

Prometheus and OpenTelemetry exporter for Claude.ai session and weekly usage
metrics, and for Codex quota. Polls the usage API for each configured account and
exposes utilization percentages and reset timestamps as metrics.

<img width="1944" height="1128" alt="image" src="https://github.com/user-attachments/assets/82e79332-9c52-4509-b7f1-336e501be3b1" />

Inspired by [claude-multi-account-usage](https://github.com/erkantaylan/claude-multi-account-usage).

## How it works

The exporter reads Claude account credentials from `accounts.yaml` and Codex
account names from `CODEX_ACCOUNTS` (see [Codex accounts](#codex-accounts)). It
polls each account on its own goroutine. Results are
exposed as OpenTelemetry metrics via a Prometheus `/metrics` endpoint (and
optionally pushed over OTLP).

### Adaptive polling

Poll frequency adjusts automatically based on activity:

| State | Behaviour |
|-------|-----------|
| **Active** | Polls every `activeInterval` (default 30 s) whenever usage values change between polls |
| **Idle back-off** | After `idleThreshold` (default 3) consecutive unchanged polls, the interval doubles on each poll up to `idleInterval` (default 5 m) |
| **Reset burst** | When a usage window reset is less than `resetBurstWindow` (default 2 m) away, the interval snaps back to `activeInterval` regardless of idle state |

Any change in a utilization value immediately resets the
interval to `activeInterval`.

After a failed poll the exporter waits at least 3 minutes before it asks for that
account again. Further failures lengthen the wait, up to 5 minutes. If the
service sends a longer `Retry-After`, the exporter waits that long instead, up to
24 hours. Each of these waits is up to 30 seconds longer than that, so that
accounts refused together don't all try again together. The first successful poll returns the account to the table above. A
Codex account that needs a sign-in keeps its normal interval, so a new sign-in is
soon noticed.

The log line for a refused poll says who refused it. A Cloudflare challenge in
front of the service may pass by itself. A 401 or 403 from the service itself
usually means that the account's credentials need replacing.

## Metrics

Every metric carries an `account` label, the name you gave the account.

### Claude

Claude metrics also carry an `org_id` label (the organization ID). It is the join
key between these metrics and Claude Code OTEL metrics, which emit
`organization.id` as a resource attribute, so you can see which CC host is
consuming which account's quota.

| Metric | Type | Unit | Description |
|--------|------|------|-------------|
| `claude_usage_session_utilization_percent` | Gauge | % | 5-hour session window utilization (0–100) |
| `claude_usage_weekly_utilization_percent` | Gauge | % | 7-day weekly utilization (0–100) |
| `claude_usage_session_reset_seconds` | Gauge | seconds | Unix timestamp when the 5-hour session window resets |
| `claude_usage_weekly_reset_seconds` | Gauge | seconds | Unix timestamp when the 7-day weekly limit resets |
| `claude_usage_poll_last_success_seconds` | Gauge | seconds | Unix timestamp of the last successful poll |
| `claude_usage_poll_interval_seconds` | Gauge | seconds | Current adaptive poll interval |
| `claude_usage_poll_errors_total` | Counter | | Total number of failed polls |

### Codex

| Metric | Type | Unit | Labels | Description |
|--------|------|------|--------|-------------|
| `codex_usage_limit_utilization_percent` | Gauge | % | `account`, `limit`, `limit_name`, `window` | Percentage of the limit used |
| `codex_usage_limit_reset_seconds` | Gauge | seconds | `account`, `limit`, `limit_name`, `window` | Unix timestamp when the limit's window resets |
| `codex_usage_poll_last_success_seconds` | Gauge | seconds | `account` | Unix timestamp of the last successful poll |
| `codex_usage_poll_interval_seconds` | Gauge | seconds | `account` | Current adaptive poll interval |
| `codex_usage_sign_in_needed` | Gauge | | `account` | 1 when you must sign the account in, otherwise 0 |
| `codex_usage_poll_errors_total` | Counter | | `account` | Failed polls, not counting those that need a sign-in |

- `limit` is Codex's id for the limit. The main limit is `codex`.
- `limit_name` is the name to display. It equals `limit` when Codex gives no name.
- `window` is the length of the limit's window, such as `7d` or `5h`.

A limit that Codex stops reporting leaves the scrape at the next successful poll.
After a failed poll the last readings stay, so check
`codex_usage_poll_last_success_seconds` to see how old they are.

## OTLP support

The Prometheus pull endpoint is always enabled. To also push metrics over OTLP
(gRPC), set the standard OpenTelemetry environment variable:

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4317
```

Any other `OTEL_EXPORTER_OTLP_*` variables (headers, TLS, etc.) are respected
by the underlying Go OTLP SDK.

## Getting credentials

Both values come from your browser while logged in to [claude.ai](https://claude.ai).

**orgId**

1. Open DevTools → Network tab
2. Reload claude.ai and find any request to `claude.ai/api/organizations/...`
3. The UUID in the URL path is your `orgId`

Or: DevTools → Application → Cookies → `claude.ai` → find the `__Host-user-preferences` or similar cookie and look for an org UUID in its value. The network request method is more reliable.

**sessionKey**

1. DevTools → Application → Cookies → `claude.ai`
2. Find the cookie named `sessionKey` — its value starts with `sk-ant-sid`
3. Copy the full value

> **Note:** Session cookies expire. When the log says that Claude itself refused an account's poll with HTTP 401 or 403, its `sessionKey` needs refreshing. The `claude_usage_poll_errors_total` metric and the Grafana dashboard will alert you when this happens.

## Configuration

Create an `accounts.yaml` (see `accounts.example.yaml`):

```yaml
# Tuning (all optional — defaults shown):
activeInterval: 30s    # poll interval when usage is changing
idleInterval: 5m       # max poll interval when usage is stable
idleThreshold: 3       # unchanged polls before back-off starts
resetBurstWindow: 2m   # snap to activeInterval when a reset is this close
listenAddr: ":9091"    # Prometheus /metrics listen address

accounts:
  - name: personal
    orgId: "your-org-id"            # from claude.ai cookies / network requests
    sessionKey: "sk-ant-sid..."     # sessionKey cookie value

  - name: work
    orgId: "your-work-org-id"
    sessionKey: "sk-ant-sid..."
```

If you only have Codex accounts, you need no accounts file.

### Environment variables

| Variable | Default | Description |
|----------|---------|-------------|
| `ACCOUNTS_FILE` | `accounts.yaml` | Path to the accounts config file |
| `LISTEN_ADDR` | `:9091` | Override `listenAddr` from config |
| `CODEX_ACCOUNTS` | *(unset)* | Codex account names, separated by commas |
| `CODEX_LOGIN_DIR` | `codex-logins` | Where Codex logins are stored. The image sets `/var/lib/claude-usage-exporter/codex` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | *(unset)* | Enable OTLP push exporter |

## Codex accounts

A Codex account needs a name and its own sign-in. The name is yours to choose and
becomes the `account` label. Codex support needs version 0.4.0 or later. If you
already have an older image, run `docker compose pull` or `docker pull` first.

### Before you sign in

- **The exporter signs in as Codex does,** using the Codex app's identity. It
  does not run Codex or its app server, and it renews the login by calling
  OpenAI's refresh service itself.
- **OpenAI limits app-server authentication.** Its
  [app-server page](https://learn.chatgpt.com/docs/app-server#auth-endpoints)
  says: "App-server authentication has never been permitted for commercial or
  hosted services." It lets people who built a local or open-source application
  on it keep using it, and recommends moving to Sign in with ChatGPT.
- **OpenAI's guide for CI/CD runners supports a different way to refresh a
  login.** The
  [guide](https://learn.chatgpt.com/docs/auth/ci-cd-auth) has you run Codex
  and keep the login it refreshes, not call the refresh service yourself. The
  exporter calls it itself.
- **We found nothing from OpenAI that settles whether a private tool may do
  this.** The risk is to your account, so it is yours to weigh.
- **The quota address is undocumented.** It may change or stop working without
  notice.
- **Do not share a login between processes.** Renewing a login can replace its
  renewal token, and OpenAI rejects a token that has already been used. Sign in
  separately for each running exporter, and do not copy its stored logins.

### Sign in with Docker Compose

1. Do step 1 of the [quickstart](#quickstart-docker-compose) to create
   `accounts.yaml`. If you only have Codex accounts, run `touch accounts.yaml`
   instead, because the Compose file mounts it.

2. Name your accounts in a `.env` file beside `docker-compose.yaml`:

   ```bash
   echo 'CODEX_ACCOUNTS=personal' >> .env
   ```

3. Start the stack, then sign the account in:

   ```bash
   docker compose up -d
   docker compose exec exporter claude-usage-exporter codex-sign-in personal
   ```

The login is kept in the `codex-logins` volume. It survives `docker compose down`,
but `docker compose down -v` deletes it.

### Sign in with Docker

1. Create `accounts.yaml` as described in [Configuration](#configuration). If
   you only have Codex accounts, skip this and leave out the first `-v` line
   below.

2. Start the exporter with a volume for the login:

   ```bash
   docker run -d --name claude-usage-exporter \
     -v /path/to/accounts.yaml:/config/accounts.yaml:ro \
     -v codex-logins:/var/lib/claude-usage-exporter/codex \
     -e CODEX_ACCOUNTS=personal \
     -p 9091:9091 \
     ghcr.io/codeforbreakfast/claude-usage-exporter:latest
   ```

3. Sign the account in:

   ```bash
   docker exec -it claude-usage-exporter claude-usage-exporter codex-sign-in personal
   ```

The login is kept in the `codex-logins` volume. If
you run the container as a user other than root, that user must be able to write
to the volume.

### Enter the code

The sign-in command prints an address and a code. Open the address in a browser
on any machine and enter the code within 15 minutes. The command says `Signed in`
when it is done, and the exporter reads the quota at its next poll. No restart is
needed.

If OpenAI will not accept the code, enable device code login in your ChatGPT
security settings. In a workspace, an admin enables it in the workspace
permissions.

Repeat the sign-in for each account in `CODEX_ACCOUNTS`. When
`codex_usage_sign_in_needed` is 1, sign that account in again.

## Quickstart (Docker Compose)

The fastest way to get a working stack with Prometheus and Grafana:

1. Copy `accounts.example.yaml` to `accounts.yaml` and fill in your credentials:

   ```bash
   cp accounts.example.yaml accounts.yaml
   # Edit accounts.yaml with your orgId and sessionKey values
   ```

2. Start the stack:

   ```bash
   docker compose up -d
   ```

3. Open Grafana at [http://localhost:3000](http://localhost:3000) — the
   dashboard is pre-provisioned with no login required.

   Prometheus is available at [http://localhost:9090](http://localhost:9090) and
   the exporter metrics at [http://localhost:9091/metrics](http://localhost:9091/metrics).

To add a Codex account, see [Codex accounts](#codex-accounts).

To stop: `docker compose down`. Adding `-v` also removes stored data, including
Codex logins.

## Usage

### Nix

```bash
# Run directly, with accounts.yaml in the current directory
nix run github:CodeForBreakfast/claude-usage-exporter

# Build
nix build github:CodeForBreakfast/claude-usage-exporter

# Dev shell (Go toolchain)
nix develop github:CodeForBreakfast/claude-usage-exporter
```

To sign in a Codex account without a container, run this in the directory you
start the exporter from. The login is stored in `./codex-logins`.

```bash
CODEX_ACCOUNTS=personal nix run github:CodeForBreakfast/claude-usage-exporter -- codex-sign-in personal
```

Then start the exporter with `CODEX_ACCOUNTS=personal` set.

### Docker

Build and load the image with Nix:

```bash
nix build .#dockerImage
docker load < result
```

The loaded image is named `claude-usage-exporter:latest`. Use that name in place
of the published one to run your own build.

Run:

```bash
docker run -d \
  -v /path/to/accounts.yaml:/config/accounts.yaml:ro \
  -p 9091:9091 \
  ghcr.io/codeforbreakfast/claude-usage-exporter:latest
```

With OTLP enabled:

```bash
docker run -d \
  -v /path/to/accounts.yaml:/config/accounts.yaml:ro \
  -p 9091:9091 \
  -e OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4317 \
  ghcr.io/codeforbreakfast/claude-usage-exporter:latest
```

### Endpoints

| Path | Description |
|------|-------------|
| `/metrics` | Prometheus metrics |
| `/healthz` | Health check (HTTP 200) |

## Grafana dashboard

The bundled dashboard is `grafana/dashboards/claude-usage.json`, titled "Claude
and Codex Usage". The [Docker Compose quickstart](#quickstart-docker-compose)
loads it for you. To use it in your own Grafana, import that file. Its panels
use the default data source, so make your Prometheus the default.

- **Accounts — Last Read** shows how long ago each account was last read, and
  which Codex accounts need signing in. A reading turns yellow after 10 minutes
  and red after 15. An account that has never been read shows "Never".
- **Cumulative Usage — All Accounts** totals the 5-hour and 7-day limits of your
  Claude and Codex accounts, beside an ideal line that spends each limit evenly
  until it resets. Codex limits of any other length are left out.
- **Claude Priority Ranking** compares your Claude accounts.
- **Each Claude account** has a row, closed at first, with **Utilization Over
  Time**, **Session** and **Weekly** panels and the time to each reset.
- **Each Codex account** has a row with **Utilization Over Time** and a
  **Limits** table: every limit the account reports, the percentage used and the
  time to reset. The graph draws a dashed ideal line for each limit with a window
  of 5 hours, 7 days or 30 days.
- **Diagnostics**, also closed at first, has **Poll Errors (5m)** and **Poll
  Interval**.
