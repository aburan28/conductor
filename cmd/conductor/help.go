package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// One index of every command drives the top-level help, `conductor help all`, `conductor help
// <topic>`, `<command> -h`, and shell completion. Before this, help came in three styles (a
// prose page, a bare "Usage of up:" flag dump, or an "unknown subcommand" error with exit 1),
// and the top-level page listed pause/resume twice. A command added here shows up everywhere
// at once; a command missing here is caught by TestEveryDispatchedCommandHasHelp.

// scopeFlagHelp is the --scope description every command that takes one shares, so the
// resource syntax is spelled out wherever a user meets the flag.
const scopeFlagHelp = "resource to reserve (repeatable): path:FILE, dir:DIR, or migration:NAME; " +
	"append :read for shared read access, e.g. --scope path:internal/api.go --scope dir:docs:read"

type command struct {
	name    string
	group   string
	summary string
	// subs are the subcommands, for completion and for the help listing.
	subs []string
	// nested are the subcommands of a subcommand (github issues enable), for completion.
	nested map[string][]string
	// short marks the commands the bare `conductor help` page shows.
	short bool
	// topic is the help page printed for `conductor help <name>` and `<name> -h`. Empty means
	// the command already prints a complete page of its own on -h, which is used instead.
	topic string
	// flags means the command parses its own flags with a stock flag set, so its -h output
	// (the flag list) follows the topic.
	flags bool
}

var commandGroups = []string{"Get started", "Coordinate", "Work", "Territory", "Dispatch", "Sessions and machines", "Team and access", "Other"}

var commands = []command{
	// Get started
	{name: "leader", group: "Get started", short: true, flags: true,
		summary: "run the control-plane leader with local Postgres, external Postgres or RDS",
		topic: `conductor leader — run the team's control plane in the foreground

The leader manages a local loopback Postgres database by default. Use --database external
or --database rds with DATABASE_URL or a config secret reference to skip Docker entirely.
Workers join the leader's authenticated API without receiving database credentials.
Server config, TLS and NAT flags are forwarded to conductord. Authentication defaults to
enhanced. --bootstrap initializes this operator's project and saves its login once.

Usage:
  conductor leader [--database local|external|rds] [--config FILE] [server flags]

Example:
  conductor leader --bootstrap --project myrepo
  conductor leader --database rds --config leader.yaml

See docs/LEADER.md for TLS, RDS, UPnP and Tailscale deployment examples.
`},
	{name: "up", group: "Get started", short: true, flags: true,
		summary: "start Postgres (when none is reachable), the control plane, and log in",
		topic: `conductor up — one command from nothing to a running, logged-in control plane

Starts Postgres in Docker only when no database is reachable at the DSN, starts conductord
in the background (pidfile and log under ~/.conductor/runtime), and saves a login. Running
it again is safe: whatever is already up is reused.

Usage:
  conductor up [--endpoint URL] [--addr HOST:PORT] [--dsn URL] [--project SLUG]

Example:
  conductor up
  conductor up --dsn postgres://me@localhost:5432/conductor   # an existing Postgres
`},
	{name: "down", group: "Get started", flags: true,
		summary: "stop the control plane (--db also stops Postgres)",
		topic: `conductor down — stop the control plane that conductor up started

Postgres keeps running unless --db is given.

Usage:
  conductor down [--db]

Example:
  conductor down --db
`},
	{name: "init", group: "Get started", short: true, flags: true,
		summary: "scaffold .conductor/ policy into this repository",
		topic: `conductor init — scaffold .conductor/ policy files into a repository

Writes project.yaml, policies.yaml, models.yaml, dispatch.yaml and WORKFLOW.md under
.conductor/, and adds a managed block to CLAUDE.md and AGENTS.md. Existing files are kept
unless --force is given.

Usage:
  conductor init [--dir DIR] [--force]

Example:
  cd ~/src/myrepo && conductor init
`},
	{name: "login", group: "Get started", flags: true,
		summary: "save endpoint, token, and default project",
		topic: `conductor login — save the endpoint, token, and default project this CLI uses

On the machine running the control plane no token is needed; elsewhere use the token from
a teammate's ` + "`conductor invite`" + ` (or ` + "`conductor join <link>`" + `), or --sso to sign in
through the team's identity provider (Google, GitHub, Okta, …) in your browser.

Usage:
  conductor login [--endpoint URL] [--token TOKEN] [--project SLUG]
  conductor login --sso [PROVIDER] [--endpoint URL] [--project SLUG]

Example:
  conductor login --endpoint https://conductor.example.com --token cdt_…
  conductor login --endpoint https://conductor.example.com --sso google
`},
	{name: "doctor", group: "Get started", short: true, flags: true,
		summary: "check this machine: database, daemon, versions, git, harnesses",
		topic: `conductor doctor — check that this machine is ready to use Conductor

Reports the control plane and its version, the database (when it is on this machine), where
conductord, git and Docker are, which coding harnesses are installed, and which tools are
connected to the project.

Usage:
  conductor doctor [--json]

Example:
  conductor doctor
`},
	{name: "version", group: "Get started", flags: true,
		summary: "print the CLI version (also: --version)",
		topic: `conductor version — print the version of this CLI

Usage:
  conductor version [--json]
  conductor --version

Example:
  conductor version
`},
	{name: "completion", group: "Get started",
		summary: "print a shell completion script (bash, zsh, fish)", subs: []string{"bash", "zsh", "fish"},
		topic: `conductor completion — print a shell completion script

Usage:
  conductor completion bash|zsh|fish

Example:
  conductor completion bash > ~/.local/share/bash-completion/completions/conductor
  conductor completion zsh  > "${fpath[1]}/_conductor"
  conductor completion fish > ~/.config/fish/completions/conductor.fish
`},
	{name: "integrate", group: "Get started",
		summary: "connect Claude Code, Cursor, Codex, OpenCode, … to this project"},
	{name: "dashboard", group: "Get started", short: true, flags: true,
		summary: "print a ready-to-open dashboard link",
		topic: `conductor dashboard — print a link that opens the dashboard signed in

Usage:
  conductor dashboard [--project SLUG]

Example:
  open "$(conductor dashboard)"
`},
	{name: "policy", group: "Get started", subs: []string{"lint"},
		summary: "validate .conductor/ policy files and their rules",
		topic: `conductor policy — validate the repository's .conductor/ policy

Usage:
  conductor policy lint [--dir DIR]

Example:
  conductor policy lint
`},

	// Coordinate
	{name: "status", group: "Coordinate", short: true, flags: true,
		summary: "what is in flight, and what is contested",
		topic: `conductor status — what is in flight in this project, and what is contested

Usage:
  conductor status [--project SLUG] [--json]

Example:
  conductor status
`},
	{name: "check", group: "Coordinate", short: true,
		summary: "can I start this work? (run before you edit)"},
	{name: "presence", group: "Coordinate", flags: true,
		summary: "who is working on what, right now",
		topic: `conductor presence — who is working on what, right now

Usage:
  conductor presence [--project SLUG] [--watch] [--json]

Example:
  conductor presence --watch
`},
	{name: "conflicts", group: "Coordinate", flags: true,
		summary: "open conflicts and what to do about them",
		topic: `conductor conflicts — open conflicts, and how to resolve them

Usage:
  conductor conflicts [--project SLUG] [--json]
  conductor conflicts --resolve ID [--state resolved|acknowledged|ignored] [--note WHY]

Example:
  conductor conflicts --resolve C-12 --state ignored --note "docs only; no overlap"
`},
	{name: "capabilities", group: "Coordinate", flags: true,
		summary: "which models and effort levels are live right now",
		topic: `conductor capabilities — which models and effort levels are live right now

Usage:
  conductor capabilities [--project SLUG] [--json]

Example:
  conductor capabilities
`},
	{name: "budget", group: "Coordinate", subs: []string{"show", "share", "grants"},
		summary: "the team's token budget; share part of yours",
		topic: `conductor budget — the team's token budget for this window

Usage:
  conductor budget [show]                   allowances, spend, and shares
  conductor budget share <handle> <tokens>  give a teammate part of your allowance
  conductor budget grants                   the history of shares

Example:
  conductor budget share rachel 200000

Run ` + "`conductor budget <subcommand> -h`" + ` for its flags.
`},
	{name: "board", group: "Coordinate", short: true, flags: true,
		subs:    []string{"post", "channels", "channel", "retract", "ack", "watch"},
		nested:  map[string][]string{"channel": {"create", "archive"}},
		summary: "the shared message board: post, read, and watch",
		topic: `conductor board — the project's shared message board

Posts are deliberate publications, visible to the whole project and never captured from
chats. A post holds at most 2000 characters; @handle mentions someone.

Usage:
  conductor board [channel] [--since N] [--limit N] [--task T-42] [--kind K,…]
        [--mention me|HANDLE] [--author me|HANDLE] [--thread ID] [--ack]
  conductor board post <body…|-> [--channel general] [--kind note] [--task T-42]
        [--reply-to POST_ID] [--key CLIENT_KEY]        ("-" reads the body from stdin)
  conductor board channels [--archived]
  conductor board channel create <name> [--topic T]
  conductor board channel archive <name>
  conductor board retract <post-id>
  conductor board ack <channel> <seq>
  conductor board watch [channel] [--interval 3s] [--since N]

Every subcommand takes --project and --json. Kinds: note, status, question, answer,
decision, blocker, handoff.

Example:
  conductor board post --kind blocker --task T-42 "@rachel the migration lock is held"
  conductor board general --ack
  conductor board watch --mention me

Run ` + "`conductor board <subcommand> -h`" + ` for its flags.
`},
	{name: "notify", group: "Coordinate", subs: []string{"add", "list", "remove", "test", "events"},
		summary: "send conflicts, freed territory, stalls and merges to Slack, Discord, or a webhook",
		topic: `conductor notify — send this project's events to Slack, Discord, or a webhook

Channels are project-wide and managed by maintainers. Events about private tasks go out as
"a private task", with no title, ref, or paths. Webhooks are signed (X-Conductor-Signature).

Usage:
  conductor notify [list]                               channels and their delivery health
  conductor notify add slack|discord|webhook <url|->    add a channel ("-" reads the URL from stdin)
        [--events TYPE,…] [--name LABEL]
  conductor notify test <id>                            send a test message now
  conductor notify remove <id>
  conductor notify events                               what can be sent, and the defaults

Example:
  conductor notify add slack https://hooks.slack.com/services/T…/B…/… --name "#eng-agents"
  conductor notify add webhook https://ci.example.com/hook --events scope.released,task.status_changed:done

Run ` + "`conductor notify <subcommand> -h`" + ` for its flags.
`},
	{name: "secrets", group: "Coordinate",
		subs:    []string{"list", "set", "get", "delete", "env", "inject", "push"},
		summary: "encrypted project secrets for agents and local tools",
		topic: `conductor secrets — paste credentials into Conductor's encrypted vault

Values are sealed at rest (AES-256-GCM under conductord's secret key). List responses and
SSE never include plaintext. MCP tools coord_list_secrets / coord_get_secret retrieve them
for a session; wrap injects them into the coding-agent process environment.

Usage:
  conductor secrets [list]                      names and hints (not values)
  conductor secrets set NAME                    paste a value on stdin (maintainers)
  conductor secrets get NAME                    print one value
  conductor secrets delete NAME
  conductor secrets env [--format export|dotenv|json|fish]
                                                print shell exports for eval or source
  conductor secrets inject [--shell zsh|bash|fish]
                                                add an rc snippet that eval's secrets env
  conductor secrets push claude|cursor          install into a local agent runtime

Example:
  conductor secrets set OPENAI_API_KEY
  conductor secrets inject --shell zsh
  conductor wrap claude                         # child env includes vault secrets

Gaps: Claude Code has no remote team-secrets API (push writes local settings.json env).
Cursor Cloud Agents have no public secrets-upload API in-tree — use inject locally or the
cloud product's own secret store.

Run ` + "`conductor secrets <subcommand> -h`" + ` for its flags.
`},
	{name: "quality", group: "Coordinate", subs: []string{"lint"},
		summary: "advisory quality.lint on a public task envelope (never a merge gate)",
		topic: `conductor quality — advisory lint for public task envelopes

Runs heuristic checks on summary, objective, acceptance criteria, scopes, and labels.
Findings are always advisory:true and never block merge. When CONDUCTOR_QUALITY_LINT_URL
points at a local or OpenAI-compatible endpoint, a cheap T1 model (verifier.cheap) may
add more findings. Chats and secrets are out of scope; private tasks are redacted.

Usage:
  conductor quality lint [--summary S] [--objective O] [--criterion TEXT]…
                         [--scope path:FILE|dir:DIR]… [--label L]… [--task T-42]
                         [--project SLUG] [--json]

Example:
  conductor quality lint --summary "Add retry-aware routing" \
    --criterion "go test ./internal/router/... passes" \
    --scope dir:internal/router --label backend

See docs/QUALITY_LINT.md.
`},
	{name: "delphi", group: "Coordinate",
		subs:    []string{"ask", "show", "answer", "list", "profiles", "cancel", "reconcile"},
		summary: "delegate a prompt to a frontier model through a batch API (half price, answered later)",
		topic: `conductor delphi — delegate prompts to frontier models through provider batch APIs

conductord submits each request to the provider's batch API (Anthropic Message Batches,
OpenAI Batch) with the project's key from the secret vault, and checks it every minute.
Batches cost half the interactive price and finish within 24 hours, usually much sooner.
The request text goes straight to the provider and the answer is fetched from it when you
ask; neither is stored in Conductor. Spend appears in conductor usage as "delegation".

Usage:
  conductor delphi ask [--profile ALIAS | --provider anthropic|openai --model M] [--effort E]
                       [--task T] [--label k=v] [--wait [--fallback T1,T2]]
                       [--techniques QUERY [--techniques-lib DIR]]
                       PROMPT...                (or --file F, or stdin)
  conductor delphi profiles                    tiers from the model catalog
  conductor delphi show REF                    state, tokens, cost
  conductor delphi answer [--wait] REF         the answer, fetched from the provider
  conductor delphi [list] [--state S]
  conductor delphi cancel REF
  conductor delphi reconcile REF (--adopt BATCH_ID | --abandon)   maintainers

Example:
  conductor secrets set ANTHROPIC_API_KEY
  ref=$(conductor delphi ask --task T-42 "Is this reduction sound? ...")
  conductor delphi answer --wait "$ref"

Keys: ANTHROPIC_API_KEY / OPENAI_API_KEY in the vault, or the secret an enabled inference
endpoint of that kind names. The anthropic default model is claude-mythos-5-1; openai needs
--model. A request whose submit outcome was lost stays "submitting" and is never resent:
OpenAI batches are found again automatically, Anthropic ones need reconcile.

Tiers: --profile names a model-catalog alias (.conductor/models.yaml); a profile with
harness: delphi wins over agent profiles under the same alias. Fallback: with --wait, a
refusal is resubmitted to each --fallback target in turn ("provider:model[@effort]" or a
profile; default $CONDUCTOR_DELPHI_FALLBACK) as REF-fb1, REF-fb2, ...

Run ` + "`conductor delphi <subcommand> -h`" + ` for its flags.
`},
	{name: "usage", group: "Coordinate", subs: []string{"sync"},
		summary: "tokens and cost over time, by day, harness, model, or person"},
	{name: "quota", group: "Coordinate",
		subs:    []string{"statusline", "report", "suggest"},
		summary: "how close each subscription login is to its usage limit",
		topic: `conductor quota — how close each Claude, Codex, or Cursor login is to its limit

Usage:
  conductor quota [--json] [--local] [--watch]   used %, window, reset time, source, freshness
  conductor quota statusline install|uninstall    feed Claude Code's limits in via its status line
  conductor quota report                          record a reading from your own script
  conductor quota suggest                         the login or tool with the most room left

Example:
  conductor quota --watch

Sources, and which are documented or not: docs/USAGE_LIMITS.md.
`},

	// Work
	{name: "task", group: "Work", short: true,
		subs:    []string{"list", "show", "create", "claim", "release", "done", "reopen", "handoff", "assign", "export", "link-pr", "unlink-pr"},
		summary: "file, claim, release, and hand off work",
		topic: `conductor task — file work, take it, and hand it back

Usage:
  conductor task list [--all]                  open tasks
  conductor task show <ref>                    one task
  conductor task create --title T [--scope R]  file new work
  conductor task claim <ref> | --next          take a task and its territory
  conductor task release <ref>                 hand a task back
  conductor task done <ref>                    the work merged: finish it and free its territory
  conductor task reopen <ref>                  send finished-but-unmerged work back to the queue
  conductor task handoff <ref> --to <harness>  hand off to another harness
  conductor task assign <ref>                  offer work to a session that meets a floor
  conductor task export <ref>                  write the Markdown task card
  conductor task link-pr <ref> <pull request>  link a pull request by hand (a number, owner/repo#N, or a URL)
  conductor task unlink-pr <ref> <pull request>

Example:
  conductor task create --title "Retry-aware routing" --scope dir:internal/router
  conductor task claim --next

Run ` + "`conductor task <subcommand> -h`" + ` for its flags. --scope takes path:FILE, dir:DIR or
migration:NAME, optionally followed by :read.
`},
	{name: "pulls", group: "Work", flags: true,
		summary: "the project's pull requests: task, checks, review",
		topic: `conductor pulls — the pull requests Conductor has seen on the project's repository

Each line is one pull request with its task, author, checks, and review decision. Conductor
keeps titles, states, and counts, never a pull request's body, comments, or logs. Run
` + "`conductor github status`" + ` to see which repository the project is linked to.

Usage:
  conductor pulls [--open] [--all] [--mine] [--unlinked] [--needs-review] [--failing]
                  [--task T-42] [--limit N] [--json]

  --open          open pull requests (the default)
  --all           merged and closed ones too
  --mine          you opened it (by your linked GitHub account) or you own its task
  --unlinked      not linked to any task
  --needs-review  open, ready for review, and not yet approved or sent back
  --failing       at least one failed check

Example:
  conductor pulls --needs-review
`},
	{name: "pull", group: "Work", flags: true,
		summary: "one pull request: its task, checks, review, and attempts",
		topic: `conductor pull — one pull request in detail

Usage:
  conductor pull <number | owner/repo#N | URL> [--repo owner/name] [--json]

Shows the pull request's task and how it was linked (branch, a Conductor-Task trailer, a task
reference in the body, or by hand), its checks, review decision, unresolved review threads,
mergeability, size, and the task's attempts. A pull request of someone's private task shows its
number and state only.

Example:
  conductor pull 118
`},
	{name: "inbox", group: "Work", flags: true,
		summary: "work offered to this session",
		topic: `conductor inbox — work offered to this session

Usage:
  conductor inbox [--all] [--json]
  conductor inbox --accept ID | --decline ID [--note WHY]

Example:
  conductor inbox --accept A-7
`},

	// Territory
	{name: "scope", group: "Territory", subs: []string{"add", "list"},
		summary: "reserve files and directories for a task",
		topic: `conductor scope — reserve the files and directories a task will touch

Usage:
  conductor scope add <task-ref> <resource>…   reserve resources for a task
  conductor scope list                         active reservations

A resource is path:FILE, dir:DIR, or migration:NAME. Append :read for shared read access
(the default is exclusive write).

Example:
  conductor scope add T-42 path:internal/api/handlers.go dir:docs:read
`},

	// Dispatch
	{name: "dispatch", group: "Dispatch",
		summary: "plan work, then send it to models by policy"},
	{name: "route", group: "Dispatch",
		summary: "show what the dispatch policy would decide, and why"},
	{name: "models", group: "Dispatch", subs: []string{"discover", "endpoints", "available", "pin", "unpin"},
		summary: "the model catalog; endpoints discover new models for it"},
	{name: "swarm", group: "Dispatch", subs: []string{"status", "join"},
		summary: "contribute this machine's sessions to the team's queue"},
	{name: "queue", group: "Dispatch", subs: []string{"cancel"},
		summary: "the admission queue: who is waiting for a slot"},
	{name: "peers", group: "Dispatch", flags: true,
		summary: "daemon-to-daemon mesh: link state per peer",
		topic: `conductor peers — link state for each peer daemon in the mesh

Usage:
  conductor peers [--json]

Example:
  conductor peers
`},
	{name: "wireguard", group: "Dispatch", subs: []string{"render"},
		summary: "render private WireGuard gateway and worker configuration templates",
		topic: `conductor wireguard — prepare an operator-managed private network

Usage:
  conductor wireguard render --manifest mesh.yaml --out ./wireguard-plan

Writes owner-only configuration templates and deployment instructions to a new directory.
Private keys stay on their owning nodes: replace each template's local placeholder there.
No tunnels, routes, firewall rules, or host settings are changed. See docs/WIREGUARD.md.

Example:
  conductor wireguard render --manifest mesh.yaml --out ./wireguard-plan
`},

	{name: "worker", group: "Dispatch",
		summary: "run a runner: claim, execute, verify, report"},

	// Sessions and machines
	{name: "wrap", group: "Sessions and machines", short: true,
		subs:    []string{"claude", "codex", "opencode"},
		summary: "run Claude Code, Codex, or OpenCode as a registered session",
		topic: `conductor wrap — register a session, heartbeat, then launch a coding tool

Everything after the harness name goes to the harness unchanged. Conductor's own flags come
before it.

Usage:
  conductor wrap [--model M] [--effort E] [--max-effort E] [--alias A] [--role R] <harness> [args…]

Example:
  conductor wrap claude
  conductor wrap --effort high codex --model gpt-5
`},
	{name: "pause", group: "Sessions and machines",
		summary: "freeze every agent terminal on this machine; save how to revive them"},
	{name: "resume", group: "Sessions and machines",
		summary: "wake paused sessions, reopening any closed terminals"},
	{name: "systemd", group: "Sessions and machines", subs: []string{"install", "pull-images", "status"},
		summary: "user units for postgres + conductord (+ vLLM) with image pre-pulls",
		topic: `conductor systemd — user units for postgres + conductord (+ vLLM)

Usage:
  conductor systemd install      write the user units (postgres, conductord, optional vLLM)
  conductor systemd pull-images  pre-pull every image the units need
  conductor systemd status       which unit images are cached locally

Example:
  conductor systemd install

Run ` + "`conductor systemd <subcommand> -h`" + ` for its flags.
`},
	{name: "accounts", group: "Sessions and machines", subs: []string{"add", "list", "switch", "exhaust", "ok", "login", "use", "unbind", "alias", "unalias"},
		summary: "harness login profiles: switch accounts, or give a project its own",
		topic: `conductor accounts — harness login profiles resume-all can switch between

Usage:
  conductor accounts add <harness> <name>          snapshot the harness's current login as <name>
  conductor accounts list [harness]               profiles, which is active, and quota markers
  conductor accounts switch <harness> <name>       make <name> the harness's live account
  conductor accounts exhaust <harness> <name>      mark an account out of usage
  conductor accounts ok <harness> <name>           mark an account usable again
  conductor accounts login <harness> <name>        an isolated account: its own state directory
  conductor accounts use <harness> <name>          wrap this project's <harness> under that account
  conductor accounts unbind <harness>              back to the default login in this project
  conductor accounts alias <harness> <alias> <account|dir>   another name for an account
  conductor accounts unalias <harness> <alias>     forget an alias

Harnesses: claude, codex, opencode. An account is added by logging in with the harness
itself, then snapshotting; a quota marker makes resume-all prefer another account when
waking sessions after a restart.

Isolated accounts (claude, codex, cursor, opencode) never touch the live login: wrap points
the harness at the account's directory (CLAUDE_CONFIG_DIR, CODEX_HOME, XDG_DATA_HOME, or
Cursor's --user-data-dir), so two projects can run under two accounts at once. An alias
works wherever a name does, and a project bound to an alias follows it when it is re-pointed.

Example:
  conductor accounts add claude main
  conductor accounts login claude work --use
  conductor accounts alias claude acme work

Run ` + "`conductor accounts <subcommand> -h`" + ` for its flags.`},
	{name: "sessions", group: "Sessions and machines", subs: []string{"save", "list", "export", "install-hook"},
		summary: "keep agent sessions resumable past a closed terminal or reboot",
		topic: `conductor sessions — keep agent sessions resumable on this machine

Usage:
  conductor sessions save <all|pid|session-id…>   record how to resume them
  conductor sessions list                         saved, paused, and running sessions
  conductor sessions export                       the project's session history, as JSON
  conductor sessions install-hook                 save sessions automatically on exit

Example:
  conductor sessions save all

Run ` + "`conductor sessions <subcommand> -h`" + ` for its flags.
`},
	{name: "memory", group: "Sessions and machines", subs: []string{"configure", "disable", "status", "remember", "search", "timeline", "show", "forget", "context"},
		summary: "private coding-session observations in your Redis or ElastiCache store",
		topic: `conductor memory — private observations in an owner-selected Redis store

Memory is off until configured. Records are encrypted locally before Redis receives them.
Remote endpoints require verified TLS.

Usage:
  conductor memory configure --local
  conductor memory configure --url-stdin [--cluster]
  conductor memory status | disable
  conductor memory remember < note.txt
  conductor memory search WORDS | timeline ID | show ID | forget ID

Example:
  conductor memory configure --local
  conductor memory search parser
`},
	{name: "checkpoint", group: "Sessions and machines",
		subs:    []string{"capture", "list", "show", "resume", "export", "import", "push", "pull", "prune"},
		summary: "portable snapshots of a session: transcript plus working tree",
		topic: `conductor checkpoint — snapshot a session and continue it elsewhere

Usage:
  conductor checkpoint capture            snapshot a session: transcript + working tree
  conductor checkpoint list | show <id>   what has been captured
  conductor checkpoint resume <id|file>   continue here, under another --account, or another --harness
  conductor checkpoint export | import    move a checkpoint as a file
  conductor checkpoint push | pull        move checkpoints sealed via S3
  conductor checkpoint prune              delete old checkpoints

Example:
  conductor checkpoint capture && conductor checkpoint list

Run ` + "`conductor checkpoint <subcommand> -h`" + ` for its flags.
`},
	{name: "backup", group: "Sessions and machines", subs: []string{"push", "pull", "status"},
		summary: "copy this machine's resume records to and from S3",
		topic: `conductor backup — copy this machine's resume records to and from S3

Usage:
  conductor backup push     upload
  conductor backup pull     download
  conductor backup status   what is where

Example:
  conductor backup push

Run ` + "`conductor backup <subcommand> -h`" + ` for its flags.
`},
	{name: "storage", group: "Sessions and machines", subs: []string{"show", "set", "test", "unset", "profiles"},
		summary: "the bucket for sessions, checkpoints, and the database, and how to sign in to it",
		topic: `conductor storage — the bucket Conductor keeps off-machine state in

Usage:
  conductor storage show [--json]       what is configured, and where it came from
  conductor storage set …               choose the bucket and the sign-in method
  conductor storage test [--json]       sign in, then put, get, list, and delete a probe
  conductor storage unset               forget the bucket (its contents stay)
  conductor storage profiles [--json]   the AWS profiles on this machine

Sign-in methods (--auth):
  static        access key ID + secret (secret in the macOS Keychain, or the settings file)
  profile       a profile from ~/.aws: static keys, SSO, assumed role, credential_process
  environment   AWS_* variables, web identity, ECS container role, EC2 instance role

Example:
  conductor storage set --bucket my-team-conductor --region us-east-1 --auth profile --profile dev
  conductor storage test

Settings live in ~/.conductor/storage.json; CONDUCTOR_BACKUP_S3_* variables override it.
See docs/STORAGE.md.
`},
	{name: "db", group: "Sessions and machines",
		subs:    []string{"status", "backups", "base-backup", "restore", "prune", "archiving", "archive-wal", "fetch-wal"},
		summary: "keep the control-plane database durable in the storage bucket",
		topic: `conductor db — keep the control-plane database durable in the storage bucket

Postgres stays the local database. Every WAL segment is archived to the bucket as Postgres
finishes it, and base backups are streamed on a schedule, so a lost machine is rebuilt on
another to within about a minute (or to any chosen moment). Sealed with your passphrase
unless turned off. The bucket is the one ` + "`conductor storage`" + ` configures.

Usage:
  conductor db status [--json]                    last archived segment, base backups, failures
  conductor db backups [--json]                   base backups and the archived WAL range
  conductor db base-backup [--dsn DSN]            stream a base backup now (then prune)
  conductor db restore --data-dir DIR [--target-time 2026-10-07T12:00:00Z]
  conductor db prune [--keep N]
  conductor db archiving --data-dir DIR --write   point Postgres's archive_command here

Postgres runs these itself (set up by ` + "`db archiving --write`" + `):
  archive_command = 'conductor db archive-wal %p %f'
  restore_command = 'conductor db fetch-wal %f %p'

Example:
  conductor db archiving --data-dir ~/pgdata --write && pg_ctl -D ~/pgdata restart
  conductor db base-backup
  conductor db restore --data-dir ~/pgdata-restored     # on the replacement machine

See docs/STORAGE.md.
`},
	{name: "serve", group: "Sessions and machines",
		summary: "start local vLLM for OpenCode (GLM-5.3 / Qwen 3.8)"},

	// Team and access
	{name: "invite", group: "Team and access", short: true,
		summary: "give a teammate access with one link"},
	{name: "join", group: "Team and access",
		summary: "accept an invite link and log in"},
	{name: "member", group: "Team and access", subs: []string{"add", "list", "role", "remove"},
		summary: "see, add, or revoke who has access",
		topic: `conductor member — who has access to this project

Usage:
  conductor member add <handle> [--role maintainer]   add someone; a new account gets a token once
  conductor member list
  conductor member role <handle> <role>               change a member's role (never above your own)
  conductor member remove <handle>

Example:
  conductor member add rachel --role maintainer

Run ` + "`conductor member <subcommand> -h`" + ` for its flags.
`},
	{name: "token", group: "Team and access", subs: []string{"create", "list", "reset", "revoke", "revoke-all"},
		summary: "manage your own credentials",
		topic: `conductor token — manage your own credentials

Usage:
  conductor token create [--name N] [--save]   mint another token
  conductor token list                         your tokens
  conductor token reset [--save]               replace a token with a fresh one
  conductor token revoke <name>                revoke one
  conductor token revoke-all --yes             revoke every token you hold

Example:
  conductor token create --name ci

Run ` + "`conductor token <subcommand> -h`" + ` for its flags.
`},
	{name: "security", group: "Team and access", subs: []string{"status", "local", "enhanced"},
		summary: "sign in without a token on this machine, or require tokens everywhere"},
	{name: "sso", group: "Team and access", subs: []string{"status", "link", "unlink", "email"},
		summary: "single sign-on: providers, linked identities, sign-in addresses",
		topic: `conductor sso — single sign-on through Google, GitHub, Okta, or any OpenID Connect provider

Sign in with ` + "`conductor login --sso`" + `. A first sign-in links to the account an
administrator registered the provider's verified address on; there is no self-service sign-up
unless conductord runs with --sso-auto-provision.

Usage:
  conductor sso status                       providers, and the identities linked to you
  conductor sso link [PROVIDER]              add a provider's account to your login
  conductor sso email <handle> <address>     register the address a member signs in with (admin)
  conductor sso unlink <handle> <provider>   remove a member's identity and its sessions (admin)

Example:
  conductor sso email rachel rachel@example.com

Run ` + "`conductor sso <subcommand> -h`" + ` for its flags.
`},
	{name: "publish", group: "Team and access", flags: true,
		summary: "share the control plane over Tailscale (serve, and optionally funnel)",
		topic: `conductor publish — share the control plane over Tailscale in one command

Runs ` + "`tailscale serve --bg --https=443 <backend>`" + ` against the loopback daemon so the
dashboard and MCP are reachable at https://<magicdns>/ from your tailnet, and with
--funnel also from the public internet. Prints the resulting dashboard and MCP URLs and
the --public-url / invite --endpoint commands to go with them.

Usage:
  conductor publish
  conductor publish --funnel

Example:
  conductor publish --funnel
`},
	{name: "wif", group: "Team and access", subs: []string{"exec", "local"},
		summary: "launch Claude Code with OIDC workload credentials",
		topic: `conductor wif — authenticate Claude Code with workload federation

Usage:
  conductor wif local init [--key-file PATH]       create a local issuer key
  conductor wif local jwks [--key-file PATH]       export public JWKS only
  conductor wif exec --provider gcp|aws|file|local [--aws-region REGION] \
    [--identity-token-file PATH] [--key-file PATH] [--issuer URL --subject SUB] \
    --rule-id fdrl_... --organization-id UUID --service-account-id svac_... \
    [--workspace-id wrkspc_...] -- conductor wrap claude

For local, register a separate issuer with inline JWKS in Claude Console and
match the exact issuer, subject, and audience. Keep the private key on this
laptop; it is a persistent signing credential. See docs/ANTHROPIC_WIF.md.

Example:
  conductor wif exec --provider local --issuer https://laptop.example.org/wif \
    --subject conductor:laptop:adam --rule-id fdrl_... --organization-id UUID \
    --service-account-id svac_... -- claude
`},
	{name: "github", group: "Team and access", subs: []string{"setup", "install", "link", "status", "check", "issues"},
		nested:  map[string][]string{"issues": {"enable", "disable", "status", "sync"}},
		summary: "create the GitHub App, link a repo, sync its issues into tasks"},

	// Other
	{name: "hook", group: "Other", subs: []string{"pre-tool", "session-start", "session-end", "checkpoint", "memory-observe", "memory-context"},
		summary: "entry points for harness hooks (installed by conductor integrate)",
		topic: `conductor hook — entry points a coding tool's hooks call

You do not run these by hand: ` + "`conductor integrate`" + ` installs them into Claude Code,
Codex, and other tools that support hooks.

Usage:
  conductor hook pre-tool | session-start | session-end | checkpoint
  conductor hook memory-observe | memory-context

Example:
  conductor integrate claude    # installs the hooks
`},
}

// lookupCommand finds a command by name.
func lookupCommand(name string) (command, bool) {
	for _, c := range commands {
		if c.name == name {
			return c, true
		}
	}
	return command{}, false
}

// isHelpArg reports whether an argument asks for help.
func isHelpArg(arg string) bool {
	switch arg {
	case "-h", "-help", "--help", "help":
		return true
	}
	return false
}

// printShortHelp is the bare `conductor` / `conductor help` page: the commands a new user
// needs, grouped, with the way to everything else.
func printShortHelp(w io.Writer) {
	fmt.Fprintln(w, "conductor — coordinate humans and coding agents on one repository")
	for _, group := range commandGroups {
		var rows []command
		for _, c := range commands {
			if c.group == group && c.short {
				rows = append(rows, c)
			}
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n%s\n", group)
		for _, c := range rows {
			fmt.Fprintf(w, "  conductor %-14s %s\n", c.name, c.summary)
		}
	}
	fmt.Fprint(w, `
  conductor help <command>   help for one command (also: conductor <command> -h)
  conductor help all         every command
  conductor version          print the version
`)
}

// printAllHelp lists every command, grouped.
func printAllHelp(w io.Writer) {
	fmt.Fprintln(w, "conductor — coordinate humans and coding agents on one repository")
	for _, group := range commandGroups {
		fmt.Fprintf(w, "\n%s\n", group)
		for _, c := range commands {
			if c.group != group {
				continue
			}
			name := c.name
			if len(c.subs) > 0 && c.name != "wrap" {
				name += " " + strings.Join(c.subs, "|")
			}
			if len(name) > 26 {
				fmt.Fprintf(w, "  conductor %s\n  %-36s %s\n", name, "", c.summary)
				continue
			}
			fmt.Fprintf(w, "  conductor %-26s %s\n", name, c.summary)
		}
	}
	fmt.Fprintln(w, "\nRun `conductor help <command>` or `conductor <command> -h` for its usage and an example.")
}

// helpFor answers `conductor help <topic>` and `conductor <topic> -h`. It returns false when
// the command should handle the request itself.
//
// Commands that already print a full page of their own on -h (topic == "") are given the -h
// with their output on stdout, so `conductor help check | less` works like every other topic.
// Commands with a topic print it; when they also parse their own flags, their flag list
// follows. Either way the process exits 0.
func helpFor(name string, run func(args []string) error) bool {
	c, ok := lookupCommand(name)
	if !ok {
		return false
	}
	if c.topic != "" {
		fmt.Print(c.topic)
		if !c.flags {
			return true
		}
		fmt.Println()
	}
	if run == nil {
		return true
	}
	// The flag package writes -h output to os.Stderr, read at the time it prints.
	os.Stderr = os.Stdout
	_ = run([]string{"-h"})
	return true
}

// topicNames lists every command, sorted: the topics `conductor help` accepts.
func topicNames() []string {
	var names []string
	for _, c := range commands {
		names = append(names, c.name)
	}
	sort.Strings(names)
	return names
}

// commandNames is every word valid after `conductor`, sorted, for completion.
func commandNames() []string {
	names := append(topicNames(), "help")
	sort.Strings(names)
	return names
}
