# Supervising a local control plane on macOS

`conductor up` starts Postgres and `conductord` detached and unsupervised: if either dies,
nothing restarts it. On a machine where Conductor is the coordination plane for other work,
run both under launchd instead. [OPERATIONS.md](../../docs/OPERATIONS.md) explains why a
native Postgres is preferred over a container on a single-machine deployment; this is how to
keep it and the control plane alive, and small.

## Files

| File | Job |
|---|---|
| [`com.conductor.postgres.plist.example`](com.conductor.postgres.plist.example) | the database, `KeepAlive` |
| [`com.conductor.control-plane.plist.example`](com.conductor.control-plane.plist.example) | `conductord`, `KeepAlive`, started through `run-conductord.sh` |
| [`com.conductor.trim-logs.plist.example`](com.conductor.trim-logs.plist.example) | hourly log trimming |
| [`run-conductord.sh`](run-conductord.sh) | launchd entry point that loads the daemon's environment |
| [`trim-logs.sh`](trim-logs.sh) | bounds each log at one gzipped copy plus `TRIM_LOGS_CAP_MB` |

## Install

1. Copy the two scripts to `~/.conductor/bin/` and make them executable.
2. Put what `conductord` must find in its environment in `~/.conductor/conductord.env`, mode
   `0600`, as `export NAME=value` lines. launchd gives a job none of the interactive shell's
   exports, and `conductord` reads provider keys, `PATH` and `DATABASE_URL` from its
   environment and passes them to the harness processes it starts. The database DSN belongs
   here too, not on the command line where `ps` shows it.
3. Render each plist, replacing `__HOME__`, `__PG_BIN__` (the directory holding `postgres`),
   `__PG_DATA_DIR__`, `__CONDUCTOR_RUNTIME__` and `__PUBLIC_URL__`. Keep the argument list
   exactly as flags: `conductord` refuses a stray word rather than ignoring it.
4. Validate and load each one into your user's launchd domain:

```sh
plutil -lint ~/Library/LaunchAgents/com.conductor.postgres.plist
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.conductor.postgres.plist
launchctl print gui/$(id -u)/com.conductor.postgres | grep state
```

Load the database first. `conductord` exits at once when it cannot reach it, and `KeepAlive`
brings it back every `ThrottleInterval` until the database answers, so the order only decides
how many failed starts are logged.

Agents in `gui/` start at login, not at boot: after a restart the control plane comes up when
you sign in.

## One port, one database

`conductor up` starts a Docker container named `conductor-db` when nothing listens on the
DSN's port. It publishes that port on `127.0.0.1` with `--restart unless-stopped` and hands
the daemon the same DSN. On a machine with a native Postgres on that port, the container is a
second database waiting for the port: whenever the native one restarts, Docker's forward can
take it, the native postmaster then fails to bind ("could not create any TCP/IP sockets"),
and the control plane comes up against the container's database, healthy and wrong. On the
machine above, a container created during an outage held 194 tasks that the native database
never saw.

Keep one. If Postgres runs under launchd, `pg_dump` anything worth keeping out of such a
container, then `docker update --restart=no conductor-db && docker stop conductor-db`, and
bring the control plane up with `launchctl bootstrap` rather than `conductor up`, which also
starts `conductord` detached and unsupervised.

## Keep both jobs `Standard`

`ProcessType` is `Background` in many launchd examples, and it is wrong here. A Background
job runs at background priority, and macOS throttles that hard once the machine is busy. On a
MacBook Pro at a load average of about 190 (2026-12-05), the same shell loop took 0.63s at
normal priority and 70s at background priority; the control plane, started as a Background
job, did not accept a loopback connection within 20 seconds. A database and the plane every
session calls are latency-sensitive services: give them `Standard`.

## Stopping and restarting

`KeepAlive` restarts a killed process, so stop a job with launchd. To restart only the
control plane, for example after installing a new binary:

```sh
launchctl kickstart -k gui/$(id -u)/com.conductor.control-plane
```

It drained and was listening again about a second later on the machine above; `launchctl
print gui/$(id -u)/com.conductor.control-plane` shows the new pid.

To restart the database, stop the control plane first. launchd stops a job with SIGTERM, and
Postgres reads that as a smart shutdown: it refuses new connections and waits for the
sessions it has. An idle connection never ends on its own, so with the daemon's pool
attached a `bootout` of the database alone waits out launchd's `ExitTimeOut` (120s) and is
then killed. With the control plane stopped the shutdown is immediate and clean:

```sh
launchctl bootout gui/$(id -u)/com.conductor.control-plane
launchctl bootout gui/$(id -u)/com.conductor.postgres
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.conductor.postgres.plist
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.conductor.control-plane.plist
```

Three things to know:

- `launchctl bootstrap` in the same second as a `bootout` of the same label can fail with
  `Input/output error`. Wait until `launchctl print` no longer finds the job, then load it.
- Let Postgres finish going away before starting another postmaster on the same data
  directory. Its background workers can outlive the main process for a moment, and a
  postmaster that starts while they still hold the shared memory block fails with
  `pre-existing shared memory block ... is still in use`. Under load that moment is longer.
- A killed postmaster needs none of this. `KeepAlive` starts a new one at once and crash
  recovery replays the log. On the machine above, `kill -9` of the postmaster was followed
  by a ready database 1.3s later, and the control plane rode through it without
  restarting, answering 503 for under a second.

## Logs

launchd appends to `StandardOutPath` forever and has no rotation. On the machine above, two
unrotated logs had reached 171 MB and 122 MB on a boot volume that ran out of space, which is
what kept taking the database down. `com.conductor.trim-logs` runs `trim-logs.sh` hourly:
each log over `TRIM_LOGS_CAP_MB` (default 64) is copied, gzipped beside itself as `NAME.1.gz`,
and truncated. List further logs in `TRIM_LOGS`.
