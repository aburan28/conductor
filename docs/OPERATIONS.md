# Operating conductord

How to run the control plane so that it stays up, tells you when it is not, and can be put
back after a bad day. DESIGN.md §26–§28 has the reasoning; this page has the knobs.

## Probes and signals

| Endpoint | Auth | Use it for |
|---|---|---|
| `GET /v1/live` | none | Process liveness, independent of PostgreSQL. Returns 503 when shutdown begins. Use for ECS/container restart decisions. |
| `GET /v1/readyz` | none | Bounded readiness: writable PostgreSQL primary, schema compatibility, and shutdown state. Returns only `ok` or `unavailable`, with no credentials or dependency details. |
| `GET /v1/health` | none | Legacy database health. 200 when the database answers a ping, 503 otherwise. It names the failure (`"database": "unreachable"`) and never quotes the driver's error, which can carry hosts and credentials; the full error is in the log under the response's request id. |
| `GET /v1/ready` | any token | Readiness and a summary for an operator: database, schema version against this binary, the shared scheduler heartbeat (`stale` past two minutes), and the GitHub poller (`ok` / `error` / `never_ran`). 503 when degraded. |
| `GET /metrics` | see below | Prometheus text format. |

`/metrics` describes the deployment rather than any tenant's data, but it is still not
public. With no `--metrics-token` it answers only direct loopback connections, and nothing
at all when `--behind-proxy` is set (every request would appear to come from the proxy).
With `--metrics-token TOKEN` (or `CONDUCTOR_METRICS_TOKEN`) it requires
`Authorization: Bearer TOKEN` from anywhere; that token is not a user token and grants
nothing else.

The metrics, all prefixed `conductor_`:

| Metric | Type | Meaning |
|---|---|---|
| `http_requests_total{route,method,status}` | counter | Requests by route *pattern* (`GET /v1/tasks/{task}`), never by raw path. Unmatched paths share `route="unmatched"`. |
| `http_request_duration_seconds{route}` | histogram | Includes event streams, which last as long as the connection. |
| `http_requests_in_flight`, `http_panics_total` | gauge, counter | |
| `scheduler_tick_duration_seconds` | histogram | One pass over every project. |
| `scheduler_errors_total{stage}` | counter | `tick`, `project`, `prune`, `budget`, `queue`. |
| `scheduler_last_tick_timestamp_seconds` | gauge | Per process. The shared heartbeat in `/v1/ready` covers every replica. |
| `leases_active`, `leases_reclaimed_total`, `leases_extended_total` | gauge, counters | Extended means outage recovery (below). |
| `events_written_total{type}` | counter | Domain events by type. |
| `retention_deleted_total{table}` | counter | |
| `github_polls_total{outcome}` | counter | `ok`, `error`, `skipped` (another replica polled). |
| `github_webhooks_deferred_total` | counter | Deliveries left to the poller because the check pool was full. |
| `github_issue_writebacks_total{outcome}` | counter | Synced issues the write-back updated: `ok`, `error`, `forbidden` (the installation lacks `issues: write`), `rate_limited`. |
| `event_streams_open`, `event_stream_feeds`, `event_streams_rejected_total` | gauges, counter | Open dashboards, projects being polled for them, connections refused by the caps. |
| `db_pool_*` | gauges, counters | `acquired_conns`, `idle_conns`, `total_conns`, `max_conns`, `acquires_total`, `empty_acquires_total`, `acquire_wait_seconds_total`. |

Worth alerting on: `/v1/ready` failing; `rate(scheduler_errors_total[5m]) > 0` for more
than a few minutes; `leases_extended_total` increasing (there was an outage);
`db_pool_empty_acquires_total` growing quickly (the pool is too small for the load).

**Logs.** Every request gets an id: the caller's `X-Request-Id` if it sent a well-formed one,
otherwise a generated one, echoed in the response's `X-Request-Id`. Each request is logged at
Info as one line — method, route pattern, path, status, duration, bytes, principal id and
request id. Query strings, headers and bodies are never logged (a query string can carry a
token; bodies carry task titles). `/v1/health`, `/v1/ready` and `/metrics` log at Debug
unless they fail. A recovered panic is logged at Error with its stack.

## Shutdown, restarts and outages

On SIGTERM or SIGINT, conductord:

1. stops the scheduler, the GitHub poller and peer links, ends open event streams, and
   cancels background webhook checks; the notification relay sends nothing new and finishes
   recording the requests already in flight (each bounded by a 10s timeout);
2. stops accepting connections and lets in-flight requests finish;
3. waits for all of that, then closes its database pool and exits.

The whole sequence is bounded by `--shutdown-timeout` (25s). Give the process manager a
grace period a little longer than that (Kubernetes' default is 30s).

**Leases survive an outage.** A worker renews its lease by heartbeating to the control
plane, so while every replica is down — an upgrade, a crash, a Postgres maintenance window —
no lease can be renewed. Each scheduler pass stamps a heartbeat shared by all replicas; when
the gap since the last stamp exceeds `--outage-after` (by default the tick timeout plus three
ticks, at least 30s), open leases are first extended by the gap, so each has the time it had
left when the outage began. The first start against a database no scheduler has ever ticked
against (a new install, or the first start of this version) gives every open lease one full
TTL instead. This runs before the listener opens, with or without `--no-scheduler`. A worker
that died while the control plane was healthy leaves no gap and is reclaimed on time.

If you run API-only replicas (`--no-scheduler`) beside separate scheduler replicas, the
heartbeat measures the scheduler's availability, not the API's: a scheduler that stays up
while every API replica is down will reclaim leases that could not be renewed. Run the
scheduler in the same processes that serve the API (the default) unless you have a reason
not to.

## Highly available AWS deployment

[The HA deployment](../deploy/aws/ha/README.md) provides a separate CloudFormation
stack with at least two Fargate tasks across availability zones, an internal HTTPS
Application Load Balancer, and encrypted Multi-AZ RDS PostgreSQL. It does not upgrade
or migrate the single-host stack in place. Keep the scheduler enabled in every replica,
use the same sealing key, and pin one container image digest across the service.

ECS replaces tasks when either their container health or their ALB target health fails.
Both therefore use `/v1/live`: a PostgreSQL failover must not cause every healthy
application process to be replaced. Monitor `/v1/readyz` for dependency readiness;
requests can fail temporarily until the database is writable again. This deployment
does not promise uninterrupted requests during RDS failover. The pgx pool reconnects
to the stable RDS endpoint; clients should reconnect and retry reads with backoff.
Retry mutations only when their API contract makes replay safe.

MCP HTTP sessions remain in process memory. ALB cookie stickiness helps clients that
retain cookies, but does not preserve sessions when a task dies, and does not pin
clients that ignore cookies. Such clients must reinitialize after failover. Coordination
records and leases persist in PostgreSQL. Validate the actual clients before cutover.

Background work guarded by a PostgreSQL advisory lock cancels its callback context
when the lock connection fails. Callbacks must honor cancellation. This is bounded
failure detection, not fencing of remote side effects that were already issued;
external writes still need their own idempotency guarantees.

Use the runbook's failure drills before directing production clients to the new service:
stop one task, force an RDS failover, and verify a backup restore into a separate database.
Record observed recovery times and verify active coordination leases and stored data.

## Database

**Bounded calls.** Every pooled connection has `statement_timeout` (30s,
`--db-statement-timeout`) and `lock_timeout` (10s, `--db-lock-timeout`); negative disables
either. A value in the DSN itself (`?statement_timeout=...`) wins. Migrations lift both on
their own connection. Each scheduler pass is additionally bounded by `--tick-timeout` (30s),
so one hung query fails one pass instead of stalling the loop.

**Pool size.** Each process opens up to `max(8, pool_max_conns from the DSN)` connections.
That is per replica: N replicas need N times that from Postgres' `max_connections`.

**Migrations are forward-only.** conductord applies pending migrations at startup under an
advisory lock, so replicas starting together are safe. It refuses to start against a
database that has a migration it does not know — a newer conductord has run against it —
and says which. New migrations take the next unused four-digit prefix; the two `0002_*`
files predate that rule and cannot be renamed (the file name is the version a database has
recorded). The version is the whole name, applied in byte-wise order, so they are distinct
and deterministically ordered.

**Hosting.** On a personal or single-machine deployment, prefer a dedicated
Postgres instance that does not depend on a container runtime. A Docker
Desktop-backed database fails whenever the VM wedges or restarts — under heavy
host load the VM can hang while the port forward stays open, so conductord sees
brief `connection refused` windows: every request during one returns
`internal error` with a request id, and leases that expire during one are
reclaimed. A native instance under launchd/systemd does not share that failure
mode. Run it bound to `127.0.0.1` on a fixed port and point the DSN at
`127.0.0.1` (not `localhost`) so nothing else on the machine can claim the
`::1` side of the name. On macOS, a launchd agent running the postgres binary
directly needs `LC_ALL=C` in its environment, or the postmaster aborts with
"postmaster became multithreaded during startup". For plists that run a native
control plane this way, see [deploy/macos](../deploy/macos/SUPERVISION.md);
keep both jobs `Standard`, since a `Background` job is throttled to background
priority and under load stops answering. When migrating, take a
`pg_dump -Fc` first and verify row counts of a few core tables against the
source before cutting over.

For a private single-host EC2 deployment with native PostgreSQL, SSM, Tailscale
Serve, and verified S3 dumps, follow the [AWS control-plane runbook](../deploy/aws/README.md).
Its cutover keeps the source database available for rollback until the restored
service and client connections have been checked.

**Upgrades and rollback.** Back up, then start the new version; it migrates. There are no
down migrations, so rolling back means restoring the backup taken before the upgrade and
starting the old binary against it. Anything recorded between the upgrade and the rollback
is lost — keep the window short, or roll forward with a fix instead.

## Retention

The scheduler prunes, every ten minutes, in batches of 1000 rows (at most 20 batches per
table per pass, so a large backlog drains over several passes):

| Data | Kept for | Flag |
|---|---|---|
| Domain events | 90 days | `--retention-days` / `CONDUCTOR_RETENTION_DAYS` |
| Outbox rows a consumer delivered | 7 days, or the event window if shorter | (follows `--retention-days`) |
| Outbox rows never delivered | 30 days | `--outbox-undelivered-days` |
| Audit log | 365 days | `--audit-retention-days` / `CONDUCTOR_AUDIT_RETENTION_DAYS` |
| Idempotency keys | 24 hours | `--idempotency-ttl` |
| Usage buckets | 180 days (0, or at least 31: budgets look back 30) | `--usage-retention-days` |
| GitHub check-run records | 30 days | |
| Expired GitHub setup links | 1 hour after expiry | |
| Conflict edges the scanner resolved | 30 days | `--conflict-retention-days` |

0 keeps that kind forever. Two kinds of event are never pruned: the newest event of each
aggregate (sequence numbers continue from it, and consumers detect a gap by them), and an
event whose outbox row is still waiting for delivery inside the undelivered window.

A conflict edge is never pruned when a person resolved or acknowledged it (`resolved_by` is
set): that is the record of a decision. Nor is one a person marked `ignored`, which the
scanner reads to keep a dismissed conflict from coming back.

### Reclaiming a conflict_edges that grew before retention

Older builds resolved every open edge on each scan and inserted it again, so `conflict_edges`
grew by (scans × open edges), millions of rows a day at the default `-detect-every 15s`, and
nothing ever deleted one. Retention bounds the table from now on, but at 20,000 rows per pass
it drains such a backlog over days, and a plain `DELETE` never returns the space to the
filesystem. On a database that carries that history, take a backup, then rebuild the table
from the rows worth keeping:

```sql
BEGIN;
SET LOCAL lock_timeout = '10s';
LOCK TABLE conflict_edges IN ACCESS EXCLUSIVE MODE;
CREATE TEMP TABLE conflict_edges_keep ON COMMIT DROP AS
  SELECT * FROM conflict_edges
   WHERE state <> 'resolved' OR resolved_by IS NOT NULL;
TRUNCATE conflict_edges;
INSERT INTO conflict_edges SELECT * FROM conflict_edges_keep;
COMMIT;
ANALYZE conflict_edges;
```

It is one transaction, so it either applies or changes nothing. The lock is held while the
kept rows are read (they are reached through `conflict_edges_open`, so seconds, not minutes),
the space comes back at `COMMIT`, and it needs no free space beyond the kept rows.

The outbox is written in the same transaction as every event. The notification relay
(`--notify-poll`, every 3s by default) claims the undelivered rows of projects that have a
notification channel, sends them, and marks them delivered — including rows it gives up on
after retries, so a dead endpoint does not hold events past their window. Rows of projects
with no channel are never claimed; the undelivered window is what bounds them.

## HTTP limits

| Limit | Default | Flag |
|---|---|---|
| Time to send request headers | 10s | |
| Time to send a request body | 30s | `--body-timeout` |
| Idle keep-alive connection | 120s | |
| Event-stream connections, total / per principal | 1000 / 16 | `--max-streams`, `--max-streams-per-principal` |
| Concurrent webhook-triggered pull request checks | 8 | `--max-webhook-checks` |

There is no server-wide read or write timeout: both stay armed for a whole response, and the
event stream is a long-lived one. The body deadline is set only on requests that have a body
and is cleared once the body has been read. Event streams on one project share one database
poll per second, however many are open. A stream past the caps gets 503 with `Retry-After`; a
webhook past the pool is acknowledged and its pull request is picked up by the next poll.

## Outbound notifications

Notification channels (README, "Notifications") make conductord send HTTP requests to URLs
project maintainers choose, from inside your network. By default it reaches only public
addresses over https: loopback, RFC 1918, link-local (including the cloud metadata address),
CGNAT and other non-public ranges are refused on the address actually dialed, after DNS, and
redirects are not followed. Requests go out directly, not through `HTTPS_PROXY`: allow
outbound 443 from conductord to your chat provider, or name a proxy explicitly.

**Through a proxy** (`--notify-proxy http://proxy.internal:3128`, or
`CONDUCTOR_NOTIFY_PROXY`; http, https and socks5 proxies work) conductord connects only to the
proxy, which may be on a private address. Because the address it dials is then the proxy's,
it resolves each destination itself first and refuses it — without contacting the proxy, so
no CONNECT to a private target is sent — if any address is not public. **Residual risk:** the
proxy resolves the name again, and its answer can differ (another resolver, split-horizon DNS,
or a record changed in between). If the proxy can reach your internal network, have it refuse
private destinations too (Squid: `acl to_private dst 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16
127.0.0.0/8 169.254.0.0/16 100.64.0.0/10` with `http_access deny to_private`).

| Setting | Default | Flag |
|---|---|---|
| Relay poll interval (negative disables the relay) | 3s | `--notify-poll` |
| Allow loopback and private destinations (a chat server on the LAN) | off | `--notify-allow-private-networks` |
| Allow plain `http://` URLs (local testing) | off | `--notify-allow-http` |
| Forward proxy for notification requests | none | `--notify-proxy` / `CONDUCTOR_NOTIFY_PROXY` |
| Per-request timeout / channels sent to at once | 10s / 4 | |
| Retries | backoff from 15s doubling to 1h; give up after 8 attempts or 24h | |

Give every replica the same notification flags: the one that handles a request validates the
URL, and whichever claims an event sends it. `conductor_notifications_total{kind,outcome}`
counts sends (`delivered`, `retry`, `failed`, `expired`) and
`conductor_notify_relay_errors_total` counts failed passes.

## Model discovery

`conductord` asks each registered inference endpoint which models it serves every
`--model-discovery-interval` (default one hour; a negative value turns the background refresh
off, and endpoints can still be refreshed on request). It reads model names only, with the key
from the project secret vault, and connects to `https` addresses and to loopback and private
addresses over plain `http`; link-local addresses (cloud metadata) are always refused. An
environment proxy (`HTTPS_PROXY`) is honoured, with the destination checked before the proxy is
asked for it. See [INFERENCE_ENDPOINTS.md](INFERENCE_ENDPOINTS.md).

## Delphi

`conductord` checks open delphi delegations — prompts members delegated to frontier models
through provider batch APIs — every `--delphi-interval` (default one minute; a negative value
switches delphi off and its routes answer `not_configured`). One replica works at a time
(a session advisory lock), so it is safe to run several. Keys come from the project secret
vault (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, or the secret an enabled inference endpoint of
that kind names), and requests go to the providers' own API hosts; `ANTHROPIC_BASE_URL` and
`OPENAI_BASE_URL` in the server's environment redirect them through a proxy. Request text and
answers pass through and are never written to the database. See [DELPHI.md](DELPHI.md).

## The config file

`conductord --config conductor.yaml` (or `CONDUCTOR_CONFIG=conductor.yaml`) reads a YAML file
instead of, or as well as, flags. **Precedence, highest first: a command-line flag, its
environment variable, the config file, the built-in default.** The file's values are applied
through the flags themselves, so each is parsed and checked exactly like the same value typed on
the command line. Relative paths in it are relative to the file.

`conductord config check --config conductor.yaml [flags]` parses the file and the flags as the
server would, without opening the database, and either lists every problem (exit 1) or prints
each effective setting with where it came from — `flag`, `env`, `file` or `default`, secrets
redacted (exit 0). Run it in CI and before a restart. The same table is shown to the primary
organization's administrators in the dashboard (Admin → Configuration) and at
`GET /v1/admin/config`.

The file is strict: an unknown key, a wrong type, a missing `version: 1`, a secret written
inline, or a reference to an empty variable or unreadable file is an error naming the key.

| Key | Flag it sets | Notes |
|---|---|---|
| `version` | — | `1`, required |
| `server.addr` | `--addr` | |
| `server.public_url` | `--public-url` | needed (https) for single sign-on |
| `server.behind_proxy`, `server.insecure` | `--behind-proxy`, `--insecure` | |
| `server.security_mode` | `--security-mode` | `local` or `enhanced` |
| `server.tls_cert`, `server.tls_key` | `--tls-cert`, `--tls-key` | together |
| `server.secret_key_file` | `--secret-key-file` | |
| `database.url_env` / `database.url_file` | `--dsn` | by reference only; `database.url` inline is refused |
| `database.statement_timeout`, `database.lock_timeout` | `--db-statement-timeout`, `--db-lock-timeout` | durations |
| `retention.events_days`, `.audit_days`, `.outbox_undelivered_days`, `.usage_days`, `.conflicts_days` | `--retention-days`, `--audit-retention-days`, `--outbox-undelivered-days`, `--usage-retention-days`, `--conflict-retention-days` | |
| `retention.idempotency_ttl` | `--idempotency-ttl` | |
| `metrics.token_env` / `metrics.token_file` | `--metrics-token` | by reference only |
| `notifications.poll`, `.allow_private_networks`, `.allow_http`, `.proxy` | `--notify-poll`, `--notify-allow-private-networks`, `--notify-allow-http`, `--notify-proxy` | a proxy URL with credentials is refused in the file |
| `model_discovery.interval` | `--model-discovery-interval` | how often inference endpoints are asked which models they serve (default 1h; negative disables the background refresh) |
| `delphi.interval` | `--delphi-interval` | how often open delphi delegations are checked with their provider (default 1m; negative disables delphi) |
| `sso.token_ttl`, `sso.auto_provision`, `sso.default_project` | `--sso-token-ttl`, `--sso-auto-provision`, `--sso-default-project` | |
| `sso.providers[]` | `--sso-provider` | `name`, `type`, `label`, `issuer`, `client_id`, `client_secret_env` or `client_secret_file` (default `CONDUCTOR_SSO_<NAME>_CLIENT_SECRET`), `domains`, `orgs`, `api_url`, `web_url`, `groups_claim`, `trusted_email_domains`. Providers given by `--sso-provider` or `CONDUCTOR_SSO_PROVIDERS` replace the file's rather than adding to them |
| `features.<name>` | — | locks a feature flag for every organization |
| `branding.display_name`, `.accent_color`, `.login_banner`, `.logo_file` | — | locks branding; the logo is read and checked at startup |
| `policy.*` | — | locks organization policy: `require_sso`, `allowed_domains`, `allowed_github_orgs`, `auto_provision`, `default_role`, `default_project`, `group_rules`, `max_group_role`, `human_token_max_ttl`, `service_token_max_ttl`, `sso_session_ttl` |

The `features`, `branding` and `policy` sections have no flag: they apply to **every
organization on the server** and are read-only in the admin area. Durations are Go durations or
whole days (`12h`, `30d`).

**Getting back in.** If single sign-on is required and the identity provider is unavailable,
nobody's ordinary token works. Set `policy: {require_sso: false}` in the config file and
restart (the lock overrides the stored policy), or, with database access,
`UPDATE org_policies SET policy = policy - 'require_sso'`. Tokens refused while the policy was on
work again at once, because require-SSO refuses tokens rather than revoking them.

## Running more than one replica

Several conductord processes may share one database behind a load balancer. What they
agree on lives in Postgres:

- claims, leases, reservations, tasks and events (transactional, `SKIP LOCKED` scheduling);
- the scheduler's liveness heartbeat (outage recovery above), the last budget alert level
  per project, and which stalled attempts were announced, so neither a restart nor a second
  replica re-announces a budget crossing or a stall;
- notification channels and which events each has been sent: the relay claims outbox rows
  with `SKIP LOCKED`, so replicas split the backlog and each event goes to a channel once
  (receivers should still deduplicate by event id: delivery is at least once);
- the GitHub App's credentials, pending setup links, and the check run posted on each
  commit. Polling is gated by an advisory lock, so one replica polls at a time and another
  takes over when it dies. An app set up through one replica is served by all within 15s.
- issue sync's settings, resume point, and what each synced issue has been told
  (`tracker_configs`, `tracker_links`). The write-back runs under the poller's lock, so two
  replicas never comment on the same claim.

What stays per process:

- **MCP HTTP sessions** (`/mcp`). Each session's gateway — including the lease fence it is
  holding for the agent — lives in the process that answered `initialize`. A request
  carrying `Mcp-Session-Id` that reaches another replica is answered 404 ("unknown or
  expired MCP session; re-initialize"), and the agent starts a new session without the
  fence it had. Route `/mcp` with session affinity: hash on the `Mcp-Session-Id`
  request header where the load balancer supports it, or use cookie or client-IP stickiness.
  A replica restart ends its sessions either way. The stdio gateway (`conductor-mcp`) has
  no such state and needs nothing.
- **The authentication failure limiter**, which counts per process by design: N replicas
  allow N times the failures before throttling a client.
- **Event-stream feeds and caps**, which are per process; the database load is one poll per
  watched project per replica.
- **Each organization's policy**, cached for five seconds on every replica because every
  authenticated request consults it. A change made through one replica (require-SSO, a token
  lifetime, a feature) applies on the others within five seconds. Every replica must also be
  started with the same config file, or the settings it locks will differ between them.

The GitHub App's credentials are stored in the database (the `github_app` table) so every
replica can act as the app, with its private key, webhook secret and client secret sealed
under the server's secret key (next section). Replicas must therefore share that key.
`CONDUCTOR_GITHUB_APP_ID`, `CONDUCTOR_GITHUB_APP_PRIVATE_KEY` (or `_FILE`) and
`CONDUCTOR_GITHUB_WEBHOOK_SECRET` still override the stored values field by field, for a
deployment that injects the key from a secret store. A credentials file written by an older
conductord (`~/.conductor/github-app.json`) is imported (sealed) once, when the database has
no app, and is not read after that; delete it once the import is logged.

## The secret key

Secrets conductord keeps in Postgres — the GitHub App's private key, webhook secret and
client secret, each notification channel's URL and signing secret, and project secrets in
the vault (`conductor secrets`) — are sealed with AES-256-GCM under a 32-byte key that never
goes into the database. A database dump, backup or restored copy is then useless for acting
as the app (or reading vault values) without the key as well.

Where the key comes from, first match wins:

1. `CONDUCTOR_SECRET_KEY`: the key itself, base64 (`openssl rand -base64 32`). Use this to
   inject it from a secret manager.
2. `--secret-key-file PATH` or `CONDUCTOR_SECRET_KEY_FILE`.
3. `secret.key` in `CONDUCTOR_STATE_DIR`, else `~/.conductor/secret.key`.

A key file that does not exist is created (0600, in a 0700 directory) the first time
something is sealed, so a server that never sets up the GitHub App or a notification channel
never creates one.

**Every replica must use the same key.** If a replica's key differs, it cannot unseal the
stored app: it logs `the GitHub App's stored credentials cannot be unsealed`, naming the key
the row was sealed with and its own, and serves no app; `/v1/github/status` shows it as not
configured. Worse, if that replica creates the key file itself and someone runs setup
through it, the other replicas lose the app. For more than one replica, generate the key once
and give it to all of them (`CONDUCTOR_SECRET_KEY` from your secret store, or the same file
mounted read-only), before the first setup.

**Back the key up, separately from the database.** Keeping it in the same place as the dumps
defeats the purpose.

**If the key is lost**, the sealed credentials cannot be recovered, and nothing else is
affected: tasks, leases, tokens and everything else are not sealed. Start conductord with a
new key, then run `conductor github setup --replace` to create and install the app again (the
old app can be deleted in GitHub's settings), re-add notification channels
(`conductor notify remove` / `add`), and re-paste project secrets (`conductor secrets set`):
until then each notify send fails with "cannot unseal", shown as the channel's last error,
and vault open/export fails. The same applies when restoring a backup without its key.

**Rotating the key** is the same procedure: switch every replica to the new key, then run
setup again and re-set notification channels and project secrets. There is no in-place
re-encryption.

## Project secrets vault

Maintainers paste small credentials with `conductor secrets set NAME` (stdin paste preferred).
Values are sealed under the same secretbox key (purpose `conductor/project_secret/<project_id>`).
Contributors may list hints and open values for their own session (MCP `coord_get_secret`,
CLI `get` / `env`, and `conductor wrap`, which injects them into the child environment).

Local shell: `conductor secrets inject` writes an rc snippet that runs
`eval "$(conductor secrets env)"` at shell start — the rc file never holds plaintext.

Agent push helpers:

- `conductor secrets push claude` merges into `~/.claude/settings.json` `env` (Claude Code has
  no remote team-secrets API; this persists plaintext locally — prefer inject/wrap/MCP when
  possible).
- `conductor secrets push cursor` writes `~/.conductor/cursor-secrets.env` for local use.
  **Gap:** Cursor Cloud / Background Agents expose no public secrets-upload API that
  Conductor can call; configure those in Cursor's product settings or your cloud provider.

Never put vault values into task titles, progress, handoffs, or SSE payloads.

Rows stored by a conductord older than this (plaintext secrets) keep working: the first
server with a key that reads one seals it in place.

## Backup and restore

Everything conductord knows is in Postgres, except the secret key that seals the GitHub
App's secrets (above), which must be backed up separately. What is *not* in Postgres
either: agents' worktrees (on
each runner's disk), session resume records and checkpoints (`conductor backup`, on each
user's machine), and CLI logins. Back those up where they live.

**Logical backups** with `scripts/pg-backup.sh` (pg_dump's custom format; conductord can
keep running — a dump is a consistent snapshot):

```bash
export DATABASE_URL=postgres://conductor:...@db:5432/conductor?sslmode=require
scripts/pg-backup.sh backup /backups/conductor-$(date -u +%F).dump
scripts/pg-backup.sh verify /backups/conductor-2026-10-05.dump
```

Run it from cron or a systemd timer at least daily, keep several generations off the
database host, and use a `pg_dump` of the same or a newer major version than the server.

**Restore** into an empty database, then point conductord at it:

```bash
createdb conductor_restored
DATABASE_URL=postgres://.../conductor_restored scripts/pg-backup.sh restore /backups/conductor-2026-10-05.dump
conductord --dsn postgres://.../conductor_restored
```

The script refuses a target that already has a Conductor schema, and restores in one
transaction, so a failed restore leaves the target empty. On first start against the
restored database, outage recovery extends the leases that were open at backup time, giving
their workers a chance to reconnect; work that finished after the backup was taken must be
re-reported or redone.

**Point-in-time recovery.** For a team deployment, a daily dump bounds loss to a day.
For less, run Postgres with continuous WAL archiving (RDS and most managed Postgres do this
with automated backups; self-hosted, `archive_mode` plus pgBackRest or WAL-G) and restore to
a timestamp. conductord needs nothing special for either.

**RDS deployments.** Enable RDS automated backups and set a retention period before
cutover. Restore a point in time into a separate RDS instance during drills, then verify
the restored Conductor schema and API with the separately backed-up secret-sealing key.
The `conductor db archive-wal` and `base-backup` commands in [STORAGE.md](STORAGE.md)
configure a local PostgreSQL server; they do not archive an RDS instance. If an operator
also needs copies in its own S3 bucket, schedule a separate logical export and test its
restore. Store database credentials in an owner-only secret file or secret manager and
restart the affected services after rotating a password: the current pool reads its DSN
at startup. A proposed paid hosted deployment is described in
[HOSTED_DATABASE.md](HOSTED_DATABASE.md).

**Drill it.** A backup that has never been restored is a hope. Periodically restore the
latest dump into a scratch database, start a conductord against it with `--no-scheduler`
on a spare port, and check `/v1/ready`.
