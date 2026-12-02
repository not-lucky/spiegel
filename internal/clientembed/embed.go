// Package clientembed embeds the deterministic Python 3.8+ client.py,
// the refined Nix VM setup script (install_nix.sh), and POSIX bootstrap.sh.
package clientembed

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
)

//go:embed client.py
var ClientPy []byte

// ClientPySHA256 is the deterministic SHA-256 hex digest of ClientPy.
var ClientPySHA256 = func() string {
	sum := sha256.Sum256(ClientPy)
	return hex.EncodeToString(sum[:])
}()

//go:embed install_nix.sh
var InstallNixSh []byte

// InstallNixShSHA256 is the deterministic SHA-256 hex digest of InstallNixSh.
var InstallNixShSHA256 = func() string {
	sum := sha256.Sum256(InstallNixSh)
	return hex.EncodeToString(sum[:])
}()

// BootstrapSh is the secret-free POSIX shell one-liner served at GET /bootstrap.sh.
const BootstrapSh = `#!/bin/sh
set -eu
if [ -z "${SPIEGEL_URL:-}" ] || [ -z "${SPIEGEL_TOKEN:-}" ]; then
  echo "spiegel bootstrap: SPIEGEL_URL and SPIEGEL_TOKEN must be set" >&2
  exit 1
fi
BASE_HOME="${SPIEGEL_HOME:-$HOME/.spiegel}"
if ! mkdir -p "$BASE_HOME/bin" "$BASE_HOME/state" "$BASE_HOME/cache" 2>/dev/null || [ ! -w "$BASE_HOME/bin" ]; then
  BASE_HOME="${XDG_STATE_HOME:-/tmp}/spiegel"
  mkdir -p "$BASE_HOME/bin" "$BASE_HOME/state" "$BASE_HOME/cache"
fi
TARGET="$BASE_HOME/bin/spiegel"
TMP="$TARGET.tmp.$$"
curl -fsSL -H "Authorization: Bearer $SPIEGEL_TOKEN" "${SPIEGEL_URL%/}/client.py" -o "$TMP"
chmod 0755 "$TMP"
mv -f "$TMP" "$TARGET"

# Persist URL, token, and optional task ID (0600) so subsequent commands need no re-export.
(
  umask 077
  SESS_TMP="$BASE_HOME/session.json.tmp.$$"
  python3 -c 'import json, os, sys; json.dump({"url": os.environ["SPIEGEL_URL"].rstrip("/"), "token": os.environ["SPIEGEL_TOKEN"], "task_id": os.environ.get("SPIEGEL_TASK_ID", "")}, sys.stdout, indent=2)' > "$SESS_TMP"
  mv -f "$SESS_TMP" "$BASE_HOME/session.json"
)

# Auto-link into $HOME/.local/bin when it is on PATH so no manual PATH export is needed.
LINKED=""
if [ -n "${HOME:-}" ]; then
  case ":${PATH:-}:" in
    *":$HOME/.local/bin:"*)
      if mkdir -p "$HOME/.local/bin" 2>/dev/null && [ -w "$HOME/.local/bin" ]; then
        ln -sf "$TARGET" "$HOME/.local/bin/spiegel" && LINKED="$HOME/.local/bin/spiegel"
      fi
      ;;
  esac
fi

# Optionally ensure Nix is installed on the VM when SPIEGEL_ENSURE_NIX=1 (or SPIEGEL_WITH_NIX=1).
if [ "${SPIEGEL_ENSURE_NIX:-${SPIEGEL_WITH_NIX:-0}}" = "1" ]; then
  if ! command -v nix >/dev/null 2>&1 && [ ! -x "${HOME:-}/.local/bin/nix" ]; then
    NIX_TMP="$BASE_HOME/cache/install_nix.sh.tmp.$$"
    curl -fsSL -H "Authorization: Bearer $SPIEGEL_TOKEN" "${SPIEGEL_URL%/}/install-nix.sh" -o "$NIX_TMP"
    bash "$NIX_TMP" --quiet
    rm -f "$NIX_TMP"
  fi
fi

if [ -n "$LINKED" ]; then
  echo "Installed spiegel to $TARGET (linked $LINKED; saved session to $BASE_HOME/session.json)"
else
  echo "Installed spiegel to $TARGET (saved session to $BASE_HOME/session.json)"
  case ":${PATH:-}:" in
    *":$BASE_HOME/bin:"*) ;;
    *) echo "Add to PATH: export PATH=\"$BASE_HOME/bin:\$PATH\"" ;;
  esac
fi
`
