# spiegel

**spiegel** is a stateless, SHA-256 content-addressed HTTP file-sync daemon and zero-dependency remote client. It is designed to give remote coding agents, cloud sandboxes, and ephemeral VMs fast, conflict-safe, bidirectional access to local projects—optionally exposed over [Tailscale Funnel](https://tailscale.com/kb/1223/funnel).

- **Single binary host daemon** written in Go (`cmd/spiegel`) with an interactive Bubble Tea TUI (`--tui`), a loopback-only Web Inspector (`spiegel ui`), and a multi-project hub (`spiegel up`).
- **Zero-dependency remote client** (`client.py`, Python 3.8+) embedded directly in the daemon and installed on remote VMs via a single `curl | sh` bootstrap one-liner (`GET /bootstrap.sh`).
- **Conflict-safe & reversible**: SHA-256 optimistic concurrency (`409` on mismatch), 3-way sync, staging mode (`--mode stage`), transaction history with `spiegel undo`, optional Git checkpoints, and soft-delete trash snapshots.
- **Secret-safe by default**: Built-in 3-tier ignore engine blocks `.git/`, `.env`, `*.pem`, `*.key`, and SSH keys from ever leaving the host, with `--writable` glob scoping and `openat`-based path sandboxing.

---

## Installation

### Nix Flake (Recommended)

Run directly without installing:

```bash
nix run github:not-lucky/spiegel -- version
```

Build or install into your profile:

```bash
nix build github:not-lucky/spiegel
nix profile install github:not-lucky/spiegel
```

Enter a development shell (includes `go`, `gnumake`, `python3`, and `git`):

```bash
nix develop github:not-lucky/spiegel
```

You can also consume the overlay (`overlays.default`) in your NixOS or Home Manager flake to add `pkgs.spiegel`.

### Build from Source

Requires **Go 1.27+** and GNU Make:

```bash
git clone https://github.com/not-lucky/spiegel.git
cd spiegel
make build
./bin/spiegel version
```

---

## Quick Start

### 1. Start the daemon on your host machine

Serve the current directory over Tailscale Funnel with the interactive TUI:

```bash
spiegel serve . --funnel --tui
```

(`serve` is the default subcommand, so `spiegel . --funnel` also works. Without `--funnel`, `spiegel` binds loopback-only on `127.0.0.1:8787` with automatic port fallback to `8788–8797`.)

### 2. Multi-project hub (`spiegel up`)

Register project aliases once and serve them all behind a single port (`/p/<alias>`):

```bash
spiegel add @api ~/src/api
spiegel add @web ~/src/web
spiegel up --funnel --tui
```

### 3. Bootstrap on a remote VM

Copy the startup prompt printed by `spiegel` (or generate one anytime with `spiegel prompt --copy`). On the remote VM, run:

```bash
SPIEGEL_URL="https://your-host.ts.net" SPIEGEL_TOKEN="<token>" \
  sh -c 'curl -fsS -H "Authorization: Bearer $SPIEGEL_TOKEN" "$SPIEGEL_URL/bootstrap.sh" | sh'
spiegel info && spiegel pull
```

Credentials are saved (`0600`) to `~/.spiegel/session.json`, and `spiegel` is linked into `~/.local/bin/spiegel` when on `PATH`.

---

## Write Modes & Safety Guardrails

| Mode | Flag | Behavior |
| :--- | :--- | :--- |
| **Direct** (default) | `--mode direct` | Remote writes apply atomically to disk with SHA-256 base-hash verification. Deletions move files to trash unless `--hard-delete` is set. |
| **Stage** | `--mode stage` | Remote writes are queued per task ID in `~/.spiegel/staged/` without touching the working tree. Review and apply locally with `spiegel review` / `spiegel stage apply`. |
| **Read-only** | `--mode read-only` or `--read-only` | Rejects all remote write/delete operations. |

Additional host-side protections:

- `--writable <glob>` (repeatable): Restrict remote writes to matching paths (e.g., `--writable "src/**" --writable "tests/**"`).
- `--require-clean-git`: Refuse `direct` mode if the local Git working tree has uncommitted changes.
- `--git-checkpoint`: Create a `git stash create` ref before applying remote archives or patches.
- `--ttl <duration>` & `--idle-timeout <duration>`: Automatically expire (`--ttl-action shutdown|reject`) sessions after a fixed or sliding window.
- `spiegel pause` / `spiegel resume`: Immediately suspend remote access (`503`) without stopping the daemon.
- `spiegel rotate-token [--grace 5m]`: Rotate the bearer token live with an optional grace window.

---

## Ignore Engine & Secret Protection

`spiegel` evaluates paths through a 3-tier gitignore-compatible engine:

1. **Tier 1 (Mandatory)**: `.spiegel-tmp/`, `.spiegel-trash/`, `.*.spiegel.tmp`.
2. **Tier 2 (Security & Defaults)**:
   - **Security** (always blocked unless `--unsafe-allow-secrets`): `.git/`, `.hg/`, `.svn/`, `.env`, `.env.*` (except `.env.example`, `.env.template`, `.env.sample`), `*.pem`, `*.key`, `id_rsa*`, `id_ed25519*`.
   - **Defaults** (disabled via `--no-default-ignores`): common build/dependency directories such as `node_modules/`, `__pycache__/`, `*.pyc`, `.venv/`, `venv/`, `target/`, etc.
3. **Tier 3 (Project)**: `<root>/.spiegelignore` (supports `@include <file>` and hot-reloads on change) and `<root>/.gitignore` (when `--respect-gitignore`, enabled by default).

`.spiegelignore` and `.spiegel.toml` are always read-only from remote clients. Inspect how any path is classified:

```bash
spiegel ignore-check .env src/main.go node_modules/
```

---

## Configuration

`spiegel` resolves settings across 6 precedence layers (lowest to highest):

1. Built-in defaults
2. Global config: `~/.spiegel/config.toml` (or `$SPIEGEL_HOME/config.toml`)
3. Named project profile: `[projects.<alias>]` in `config.toml`
4. Project-local config: `<root>/.spiegel.toml` (shell `[hooks]` are ignored here for safety)
5. Environment variables: `SPIEGEL_*` (e.g., `SPIEGEL_MODE`, `SPIEGEL_PORT`, `SPIEGEL_TOKEN`, `SPIEGEL_WRITABLE`)
6. CLI flags

Scaffold project config files and inspect effective settings:

```bash
spiegel init --from-gitignore --with-config
spiegel config show
```

---

## Host CLI Reference

| Command | Description |
| :--- | :--- |
| `spiegel [serve] [path\|@alias] [flags]` | Start single-project sync daemon (default) |
| `spiegel up [@alias...] [flags]` | Start multi-project hub behind one port (`/p/<alias>`) |
| `spiegel add / remove / projects` | Manage registered `@alias` projects in `~/.spiegel/config.toml` |
| `spiegel init` | Scaffold `.spiegelignore` (auto-detects Go, Rust, Python, Node, Java, Web, Monorepo) and optional `.spiegel.toml` |
| `spiegel config <show\|path\|edit>` | Inspect or edit configuration |
| `spiegel prompt [session\|@alias]` | Print/copy AI agent bootstrap prompt (`--format compact\|full`, `--with-nix`, `--raw-env`) |
| `spiegel ps / stats / top` | List active sessions, live telemetry (`--watch`), and hot endpoints/clients |
| `spiegel ui / open` | Launch loopback-only local Web Inspector (`--open` launches browser) |
| `spiegel history / undo` | Inspect and roll back committed remote transactions (`--dry-run`, `--last N`) |
| `spiegel review / stage` | Manage staged tasks (`list`, `diff`, `apply`, `export`, `discard`, `gc`) |
| `spiegel trash` | Manage soft-deleted snapshots (`list`, `diff`, `restore`, `gc`) |
| `spiegel pause / resume / extend / rotate-token / stop` | Live session control over local Unix socket |
| `spiegel logs` | View or tail (`-f`) structured JSONL session logs |
| `spiegel ignore-check` | Explain ignore and `--writable` rules for paths |
| `spiegel nix <status\|install\|print>` | Inspect, install, or print the embedded `nix-portable` VM setup script |
| `spiegel doctor [--fix] [--json]` | Run pre-flight diagnostics and repair permissions/stale sockets |
| `spiegel completion <bash\|zsh\|fish>` | Generate shell completion scripts |

---

## Remote Client CLI Reference (`client.py`)

Installed on the remote VM via `bootstrap.sh`:

- **Session & Health**: `info`, `status`, `summary`, `ping`, `health`, `env`, `login`, `logout`, `self-update`, `keepalive`, `doctor`
- **Sync & Transfer**: `pull`, `push`, `push-git [--dry-run]`, `sync [--on-conflict sidecar]`, `watch`, `diff [--stat]`, `patch`, `conflicts`, `resolve`, `get`, `put`, `rm`, `mv`, `cp`, `touch`
- **Remote Inspection** (fast, without full pull): `tree`, `ls`, `stat`, `recent`, `search`, `grep`, `cat`, `head`, `tail`, `find`, `du`, `wc`, `ignore-check`, `verify` / `check`
- **Nix on VM**: `spiegel nix ensure` (installs `nix-portable` without root or `/nix`, configures flakes, CA certs, and caches `flake-registry.json`)

**Client Exit Codes**:
- `0`: Success
- `1`: General error
- `2`: Conflict (both sides modified a file)
- `3`: Auth or TTL expired
- `4`: Daemon paused (`503`)

---

## Development & Testing

Run checks using `make` or inside `nix develop`:

```bash
make vet      # go vet ./...
make test     # go test -race -v -count=1 ./...
make bench    # go test -bench=. -benchmem -run='^$' ./internal/server
make build    # build bin/spiegel
```

Or validate the full Nix build and test suite:

```bash
nix flake check
```

### Repository Layout

- `cmd/spiegel/` — CLI entrypoint, flag/config resolution, subcommands, and prompt builder
- `internal/server/` — HTTP API v1 daemon, auth/TTL/pause middleware, multi-project hub, control socket, Web Inspector
- `internal/clientembed/` — Embedded `client.py`, `bootstrap.sh`, and `install_nix.sh`
- `internal/tui/` — Bubble Tea + Lip Gloss interactive terminal dashboard
- `internal/config/` — Zero-dependency TOML parser, precedence stack, `~/.spiegel` home layout
- `internal/ignore/` — 3-tier ignore matcher, `@include` loader, `--writable` globs
- `internal/sandbox/` — `openat`-based path confinement and safe trash copies
- `internal/stage/`, `internal/txlog/`, `internal/patch/`, `internal/hashcache/`, `internal/pool/`, `internal/ratelimit/`, `internal/idempotency/`, `internal/events/`, `internal/lock/`, `internal/funnel/` — Core sync, concurrency, and transport primitives
