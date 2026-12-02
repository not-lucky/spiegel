#!/usr/bin/env bash
# Setup script for Nix (via nix-portable) on Linux / Gemini Task VMs.
# Part of spiegel (GET /install-nix.sh | spiegel nix ensure).
#
# - Idempotent & fast: exits early when working Nix is already present (unless --force)
# - Respects native /nix installations without clobbering them
# - Installs nix-portable without root or /nix, with retry + atomic temp cleanup
# - Configures bubblewrap runtime, system CA certs, flakes, and substituters
# - Caches & validates flake-registry.json locally (avoids 30s timeout in restricted networks)
# - Wraps nix commands in POSIX sh (bypassing BASH_ENV) and preserves caller PWD
# - Safe to source (`source install_nix.sh`) or execute (`bash install_nix.sh`)

_spiegel_nix_setup_main() {
  local _old_shell_opts
  _old_shell_opts="$(set +o)"
  set -euo pipefail

  local NP_VERSION="${SPIEGEL_NIX_VERSION:-${NP_VERSION:-v012}}"
  local UA="Mozilla/5.0 (compatible; Google-Agent; +https://developers.google.com/crawling/docs/crawlers-fetchers/google-agent)"
  local BIN_DIR="${NIX_BIN_DIR:-$HOME/.local/bin}"
  local NIX_CONF_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/nix"
  local NP_BIN="$BIN_DIR/nix-portable"
  local REGISTRY_CACHE="$NIX_CONF_DIR/flake-registry.json"
  local GIT_BIN
  GIT_BIN="$(command -v git 2>/dev/null || echo /usr/bin/git)"

  local FORCE=0
  local QUIET=0
  local CHECK_ONLY=0
  local WITH_EXAMPLE=0
  local EXAMPLE_DIR="$HOME/nix-flake-project"

  while [ $# -gt 0 ]; do
    case "$1" in
      --force|--update|-f)
        FORCE=1
        shift
        ;;
      --quiet|-q)
        QUIET=1
        shift
        ;;
      --check|--status)
        CHECK_ONLY=1
        shift
        ;;
      --with-example)
        WITH_EXAMPLE=1
        if [ $# -gt 1 ] && [[ "${2:-}" != -* ]]; then
          EXAMPLE_DIR="$2"
          shift
        fi
        shift
        ;;
      -h|--help)
        cat <<'HELP'
Usage: install_nix.sh [OPTIONS]

Options:
  --check, --status       Check whether Nix is installed and working (no changes)
  --force, --update, -f   Re-download nix-portable and refresh flake-registry.json
  --quiet, -q             Suppress non-error progress output
  --with-example [DIR]    Create an example Nix flake project (default: ~/nix-flake-project)
  -h, --help              Show this help message

Environment:
  NP_VERSION / SPIEGEL_NIX_VERSION   nix-portable release tag (default: v012)
  NIX_BIN_DIR                        wrapper install dir (default: ~/.local/bin)

Tip: Source this script (`source install_nix.sh`) to add Nix to your
current shell's PATH immediately.
HELP
        eval "$_old_shell_opts"
        return 0
        ;;
      *)
        echo "spiegel nix: unknown option: $1 (use --help for usage)" >&2
        eval "$_old_shell_opts"
        return 1
        ;;
    esac
  done

  # Color helpers (respect NO_COLOR and non-TTY outputs)
  local C_RESET="" C_BOLD="" C_GREEN="" C_CYAN="" C_YELLOW="" C_RED=""
  if [ -t 1 ] && [ -z "${NO_COLOR:-}" ]; then
    C_RESET=$'\033[0m'
    C_BOLD=$'\033[1m'
    C_GREEN=$'\033[32m'
    C_CYAN=$'\033[36m'
    C_YELLOW=$'\033[33m'
    C_RED=$'\033[31m'
  fi

  local step_total=5
  _step() { [ "$QUIET" -eq 1 ] && return 0; printf '%s[%s/%d]%s %s%s%s\n' "$C_CYAN" "$1" "$step_total" "$C_RESET" "$C_BOLD" "$2" "$C_RESET"; }
  _ok()   { [ "$QUIET" -eq 1 ] && return 0; printf '  %s✓%s %s\n' "$C_GREEN" "$C_RESET" "$1"; }
  _warn() { printf '  %s!%s %s\n' "$C_YELLOW" "$C_RESET" "$1" >&2; }

  # Ensure BIN_DIR is checked on PATH for detection
  case ":$PATH:" in
    *":$BIN_DIR:"*) ;;
    *) export PATH="$BIN_DIR:$PATH" ;;
  esac

  # Detect existing Nix installation
  local EXISTING_NIX="" EXISTING_VER="" NIX_KIND="none"
  if EXISTING_NIX="$(command -v nix 2>/dev/null || true)" && [ -n "$EXISTING_NIX" ]; then
    if EXISTING_VER="$("$EXISTING_NIX" --version 2>/dev/null || true)" && [ -n "$EXISTING_VER" ]; then
      if [ -x "$NP_BIN" ] && [ "$EXISTING_NIX" = "$BIN_DIR/nix" ]; then
        NIX_KIND="nix-portable"
      else
        NIX_KIND="native"
      fi
    fi
  fi

  if [ "$CHECK_ONLY" -eq 1 ]; then
    if [ "$NIX_KIND" != "none" ]; then
      printf 'nix: installed (%s, %s, %s)\n' "$EXISTING_VER" "$NIX_KIND" "$EXISTING_NIX"
      eval "$_old_shell_opts"
      return 0
    else
      printf 'nix: not installed\n' >&2
      eval "$_old_shell_opts"
      return 1
    fi
  fi

  # Fast path: native Nix already working and not forcing reinstall
  if [ "$NIX_KIND" = "native" ] && [ "$FORCE" -eq 0 ] && [ "$WITH_EXAMPLE" -eq 0 ]; then
    _ok "Native Nix already available: $EXISTING_VER ($EXISTING_NIX)"
    eval "$_old_shell_opts"
    return 0
  fi

  # Track temp files for cleanup on error/interrupt
  local _TMP_FILES=()
  _cleanup_tmp() {
    local f
    for f in "${_TMP_FILES[@]:-}"; do
      [ -n "$f" ] && rm -f "$f" 2>/dev/null || true
    done
  }

  # Write file atomically only when content actually changed
  _write_if_changed() {
    local target="$1" mode="${2:-0644}" tmp="${1}.tmp.$$"
    _TMP_FILES+=("$tmp")
    cat > "$tmp"
    chmod "$mode" "$tmp"
    if [ -e "$target" ] && cmp -s "$tmp" "$target"; then
      rm -f "$tmp"
      return 1
    fi
    mv -f "$tmp" "$target"
    return 0
  }

  local ARCH NP_ARCH
  ARCH="$(uname -m)"
  case "$ARCH" in
    x86_64|amd64) NP_ARCH="x86_64" ;;
    aarch64|arm64) NP_ARCH="aarch64" ;;
    *)
      printf '%sError:%s Unsupported architecture: %s\n' "$C_RED" "$C_RESET" "$ARCH" >&2
      eval "$_old_shell_opts"
      return 1
      ;;
  esac

  # Detect system CA certificate bundle
  local CA_BUNDLE="/etc/ssl/certs/ca-certificates.crt"
  local _ca
  for _ca in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem; do
    if [ -r "$_ca" ]; then
      CA_BUNDLE="$_ca"
      break
    fi
  done

  # Detect noexec /tmp (common on cloud/sandbox VMs; breaks `go test`, compilers, etc.)
  local EXEC_TMPDIR=""
  if awk '$2 == "/tmp" && $4 ~ /(^|,)noexec(,|$)/ { found=1 } END { exit !found }' /proc/mounts 2>/dev/null; then
    EXEC_TMPDIR="$HOME/.cache/tmp"
    mkdir -p "$EXEC_TMPDIR"
    chmod 0700 "$EXEC_TMPDIR"
  fi

  mkdir -p "$BIN_DIR" "$NIX_CONF_DIR"

  # 1. Install nix-portable
  _step 1 "Installing nix-portable ($NP_VERSION, $NP_ARCH)..."
  if [ ! -x "$NP_BIN" ] || [ "$FORCE" -eq 1 ]; then
    local dl_tmp="${NP_BIN}.tmp.$$"
    _TMP_FILES+=("$dl_tmp")
    if ! curl -fsSL --retry 3 --retry-delay 1 --connect-timeout 10 --max-time 120 \
      -A "$UA" -o "$dl_tmp" \
      "https://github.com/DavHau/nix-portable/releases/download/${NP_VERSION}/nix-portable-${NP_ARCH}"; then
      _cleanup_tmp
      printf '%sError:%s Failed to download nix-portable (%s/%s)\n' "$C_RED" "$C_RESET" "$NP_VERSION" "$NP_ARCH" >&2
      eval "$_old_shell_opts"
      return 1
    fi
    chmod 0755 "$dl_tmp"
    mv -f "$dl_tmp" "$NP_BIN"
    _ok "Downloaded nix-portable to $NP_BIN"
  else
    _ok "Already installed at $NP_BIN (use --update to refresh)"
  fi

  # 2. Create Nix wrapper scripts (POSIX sh so BASH_ENV cannot reset PWD)
  _step 2 "Configuring Nix wrapper scripts in $BIN_DIR..."
  local wrappers_updated=0
  if _write_if_changed "$BIN_DIR/nix" 0755 <<EOF; then
#!/bin/sh
export NP_RUNTIME="\${NP_RUNTIME:-bwrap}"
export NP_GIT="\${NP_GIT:-$GIT_BIN}"
export NIX_SSL_CERT_FILE="\${NIX_SSL_CERT_FILE:-$CA_BUNDLE}"
export SSL_CERT_FILE="\${SSL_CERT_FILE:-$CA_BUNDLE}"
export NIX_PATH="\${NIX_PATH:-nixpkgs=https://github.com/NixOS/nixpkgs/archive/nixpkgs-unstable.tar.gz}"
$([ -n "$EXEC_TMPDIR" ] && printf 'if [ -z "${TMPDIR:-}" ] || [ "$TMPDIR" = "/tmp" ]; then
  mkdir -p "%s"
  export TMPDIR="%s"
  export GOTMPDIR="${GOTMPDIR:-%s}"
fi
' "$EXEC_TMPDIR" "$EXEC_TMPDIR" "$EXEC_TMPDIR")

# Re-exec into bash with BASH_ENV cleared so ~/.bashrc (which may cd elsewhere)
# never clobbers the caller's PWD.
if [ -z "\${_NIX_WRAPPER_EXEC:-}" ]; then
  export _NIX_WRAPPER_EXEC=1
  export _NIX_CALLER_PWD="\$PWD"
  BASH_ENV= exec bash "\$0" "\$@"
fi
unset _NIX_WRAPPER_EXEC

ORIG_PWD="\${_NIX_CALLER_PWD:-\$PWD}"
unset _NIX_CALLER_PWD
ARGS=()
SUBCMD="\${1:-}"
SUBSUB="\${2:-}"

_resolve_rel() {
  local p="\$1"
  case "\$p" in
    .|./*|../*)
      local path_part="\${p%%#*}"
      local frag_part=""
      [[ "\$p" == *"#"* ]] && frag_part="#\${p#*#}"
      printf '%s%s' "\$(realpath -m "\$ORIG_PWD/\$path_part")" "\$frag_part"
      ;;
    .#*)
      printf '%s#%s' "\$ORIG_PWD" "\${p#.#}"
      ;;
    *)
      printf '%s' "\$p"
      ;;
  esac
}

for arg in "\$@"; do
  case "\$arg" in
    .|./*|../*|.#*) ARGS+=("\$(_resolve_rel "\$arg")") ;;
    *) ARGS+=("\$arg") ;;
  esac
done

# Default to \$ORIG_PWD when running flake commands without an explicit target
case "\$SUBCMD" in
  develop|build|run|fmt)
    has_ref=0
    skip_next=0
    for arg in "\${ARGS[@]:1}"; do
      if [ "\$skip_next" -eq 1 ]; then skip_next=0; continue; fi
      case "\$arg" in
        --) break ;;
        --command|-c|--arg|--argstr|--override-input|-I|-o|--out-link) skip_next=1 ;;
        -*) ;;
        *) has_ref=1; break ;;
      esac
    done
    if [ "\$has_ref" -eq 0 ] && [ -f "\$ORIG_PWD/flake.nix" ]; then
      ARGS=("\${ARGS[0]}" "\$ORIG_PWD" "\${ARGS[@]:1}")
    fi
    ;;
  flake)
    case "\$SUBSUB" in
      check|lock|update|show|metadata|info)
        has_ref=0
        for arg in "\${ARGS[@]:2}"; do
          case "\$arg" in
            -*) ;;
            *) has_ref=1; break ;;
          esac
        done
        if [ "\$has_ref" -eq 0 ] && [ -f "\$ORIG_PWD/flake.nix" ]; then
          ARGS+=("\$ORIG_PWD")
        fi
        ;;
    esac
    ;;
esac

exec "$NP_BIN" nix "\${ARGS[@]}"
EOF
    wrappers_updated=1
  fi

  local cmd
  for cmd in nix-shell nix-env nix-build nix-instantiate nix-store nix-channel nix-collect-garbage; do
    if _write_if_changed "$BIN_DIR/$cmd" 0755 <<EOF; then
#!/bin/sh
export NP_RUNTIME="\${NP_RUNTIME:-bwrap}"
export NP_GIT="\${NP_GIT:-$GIT_BIN}"
export NIX_SSL_CERT_FILE="\${NIX_SSL_CERT_FILE:-$CA_BUNDLE}"
export SSL_CERT_FILE="\${SSL_CERT_FILE:-$CA_BUNDLE}"
export NIX_PATH="\${NIX_PATH:-nixpkgs=https://github.com/NixOS/nixpkgs/archive/nixpkgs-unstable.tar.gz}"
$([ -n "$EXEC_TMPDIR" ] && printf 'if [ -z "${TMPDIR:-}" ] || [ "$TMPDIR" = "/tmp" ]; then
  mkdir -p "%s"
  export TMPDIR="%s"
  export GOTMPDIR="${GOTMPDIR:-%s}"
fi
' "$EXEC_TMPDIR" "$EXEC_TMPDIR" "$EXEC_TMPDIR")
exec "$NP_BIN" $cmd "\$@"
EOF
      wrappers_updated=1
    fi
  done

  if [ "$wrappers_updated" -eq 1 ]; then
    _ok "Updated wrappers (nix, nix-shell, nix-build, ...)"
  else
    _ok "Wrappers already up to date"
  fi

  # 3. Configure Nix and cache global flake-registry.json (validated before commit)
  _step 3 "Configuring Nix & caching flake registry..."
  if [ ! -s "$REGISTRY_CACHE" ] || [ "$FORCE" -eq 1 ]; then
    local reg_tmp="${REGISTRY_CACHE}.tmp.$$"
    _TMP_FILES+=("$reg_tmp")
    if curl -fsSL --connect-timeout 5 -m 10 -A "$UA" "https://channels.nixos.org/flake-registry.json" -o "$reg_tmp" \
      && grep -q '"flakes"' "$reg_tmp"; then
      mv -f "$reg_tmp" "$REGISTRY_CACHE"
      _ok "Cached global flake-registry.json"
    else
      rm -f "$reg_tmp"
      _warn "Could not fetch valid flake-registry.json; using local registry only"
    fi
  else
    _ok "Using cached flake-registry.json"
  fi

  local conf_updated=0
  if _write_if_changed "$NIX_CONF_DIR/nix.conf" 0644 <<EOF; then
experimental-features = nix-command flakes
substitute = true
fallback = true
max-jobs = auto
connect-timeout = 15
warn-dirty = false
$([ -s "$REGISTRY_CACHE" ] && printf 'flake-registry = %s\n' "$REGISTRY_CACHE")
EOF
    conf_updated=1
  fi

  if _write_if_changed "$NIX_CONF_DIR/registry.json" 0644 <<'EOF'; then
{
  "flakes": [
    {
      "from": {
        "id": "nixpkgs",
        "type": "indirect"
      },
      "to": {
        "owner": "NixOS",
        "ref": "nixpkgs-unstable",
        "repo": "nixpkgs",
        "type": "github"
      }
    }
  ],
  "version": 2
}
EOF
    conf_updated=1
  fi

  if [ "$conf_updated" -eq 1 ]; then
    _ok "Updated $NIX_CONF_DIR/nix.conf and registry.json"
  else
    _ok "Nix configuration already up to date"
  fi

  # 4. Update PATH in shell profiles (deduplicated)
  _step 4 "Ensuring PATH includes $BIN_DIR..."
  local PATH_LINE="export PATH=\"$BIN_DIR:\$PATH\""
  local rc_updated=0 rc
  for rc in "$HOME/.bashrc" "$HOME/.profile"; do
    touch "$rc"
    if ! grep -Fq "$PATH_LINE" "$rc" && ! grep -Fq 'export PATH="$HOME/.local/bin:$PATH"' "$rc"; then
      printf '\n# Nix (nix-portable via spiegel)\n%s\n' "$PATH_LINE" >> "$rc"
      rc_updated=1
    fi
  done
  if [ "$rc_updated" -eq 1 ]; then
    _ok "Added $BIN_DIR to ~/.bashrc and ~/.profile"
  else
    _ok "PATH already configured in ~/.bashrc and ~/.profile"
  fi
  if [ -n "$EXEC_TMPDIR" ]; then
    export TMPDIR="$EXEC_TMPDIR"
    export GOTMPDIR="${GOTMPDIR:-$EXEC_TMPDIR}"
    local TMP_LINE="export TMPDIR=\"$EXEC_TMPDIR\" GOTMPDIR=\"$EXEC_TMPDIR\""
    for rc in "$HOME/.bashrc" "$HOME/.profile"; do
      if ! grep -Fq "$EXEC_TMPDIR" "$rc"; then
        printf '# Executable temp dir (/tmp is mounted noexec)\n%s\n' "$TMP_LINE" >> "$rc"
      fi
    done
    _ok "Detected noexec /tmp — configured executable TMPDIR/GOTMPDIR=$EXEC_TMPDIR"
  fi

  # Optional example flake (dynamic arch, idempotent unless --force)
  if [ "$WITH_EXAMPLE" -eq 1 ]; then
    mkdir -p "$EXAMPLE_DIR"
    if [ ! -f "$EXAMPLE_DIR/flake.nix" ] || [ "$FORCE" -eq 1 ]; then
      cat <<EOF > "$EXAMPLE_DIR/flake.nix"
{
  description = "Nix flake project using nixpkgs-unstable";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
  };

  outputs = { self, nixpkgs }:
    let
      system = "${NP_ARCH}-linux";
      pkgs = nixpkgs.legacyPackages.\${system};
    in
    {
      packages.\${system}.default = pkgs.writeShellApplication {
        name = "flake-demo";
        runtimeInputs = [ pkgs.jq ];
        text = ''
          echo '{"project": "nix-flake-project", "channel": "nixpkgs-unstable", "nix": true}' | jq .
        '';
      };

      apps.\${system}.default = {
        type = "app";
        program = "\${self.packages.\${system}.default}/bin/flake-demo";
      };

      devShells.\${system}.default = pkgs.mkShell {
        packages = [
          pkgs.jq
          pkgs.ripgrep
          pkgs.tree
        ];
      };
    };
}
EOF
      if [ ! -d "$EXAMPLE_DIR/.git" ]; then
        git -C "$EXAMPLE_DIR" init -b main >/dev/null
        git -C "$EXAMPLE_DIR" config user.name "Spiegel User"
        git -C "$EXAMPLE_DIR" config user.email "spiegel@localhost"
      fi
      git -C "$EXAMPLE_DIR" add flake.nix
      _ok "Example flake ready at $EXAMPLE_DIR (${NP_ARCH}-linux)"
    else
      _ok "Example flake already exists at $EXAMPLE_DIR (use --force to overwrite)"
    fi
  fi

  # 5. Verify
  _step 5 "Verifying Nix installation..."
  local NIX_VER
  NIX_VER="$(nix --version 2>/dev/null)"
  _ok "$NIX_VER"
  local REG_OUT
  REG_OUT="$(nix registry list 2>/dev/null || true)"
  if printf '%s\n' "$REG_OUT" | grep -qE '^user[[:space:]]+flake:nixpkgs'; then
    _ok "flake:nixpkgs -> github:NixOS/nixpkgs/nixpkgs-unstable"
  else
    _warn "Could not verify flake:nixpkgs in registry"
  fi

  if [ "$QUIET" -eq 0 ]; then
    printf '\n%sNix is ready!%s\n' "$C_GREEN$C_BOLD" "$C_RESET"
    printf '  • Run unstable packages:  %snix run nixpkgs#jq -- --version%s\n' "$C_CYAN" "$C_RESET"
    printf '  • Enter project devShell: %snix develop%s (works from any project directory)\n' "$C_CYAN" "$C_RESET"
    printf '  • Check a flake:          %snix flake check%s\n' "$C_CYAN" "$C_RESET"
  fi

  _cleanup_tmp
  unset -f _step _ok _warn _write_if_changed _cleanup_tmp 2>/dev/null || true
  eval "$_old_shell_opts"
}

# Detect whether the script is being sourced or executed directly
if (return 0 2>/dev/null); then
  _spiegel_nix_setup_main "$@"
  _rc=$?
  unset -f _spiegel_nix_setup_main 2>/dev/null || true
  return "$_rc"
else
  _spiegel_nix_setup_main "$@"
  _rc=$?
  if [ "$_rc" -eq 0 ] && [[ ":$PATH:" != *":${NIX_BIN_DIR:-$HOME/.local/bin}:"* ]]; then
    printf '\nRun `export PATH="%s:$PATH"` (or `source ~/.bashrc`) to use nix in this shell.\n' "${NIX_BIN_DIR:-$HOME/.local/bin}"
  fi
  exit "$_rc"
fi
