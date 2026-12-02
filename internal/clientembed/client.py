#!/usr/bin/env python3
"""spiegel — zero-install Python 3.8+ stdlib-only sync CLI client."""

import argparse
from concurrent.futures import ThreadPoolExecutor, as_completed
import datetime
import difflib
import fnmatch
import gzip
import hashlib
import http.client
import io
import json
import os
from pathlib import Path
import random
import re
import shutil
import ssl
import stat
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
import zlib

PROTOCOL_VERSION = "1"
RETRYABLE_STATUS = {429, 502, 503, 504}
CHUNK_SIZE = 65536

TIER1_PATTERNS = [
    ".spiegel-tmp/",
    ".spiegel-trash/",
    ".*.spiegel.tmp",
]
TIER2_SECURITY_PATTERNS = [
    ".git/", ".hg/", ".svn/",
    ".env", ".env.*", "!.env.example", "!.env.template", "!.env.sample",
    "*.pem", "*.key", "id_rsa*", "id_ed25519*",
]
TIER2_DEFAULT_PATTERNS = [
    "node_modules/", "__pycache__/", "*.pyc", ".venv/", "venv/",
    "target/", "dist/", "build/", ".next/", ".cache/",
    ".DS_Store", "Thumbs.db", "*.swp", "*.swo", "*~",
]
PROTECTED_FILES = {".spiegelignore", ".syncignore", ".spiegel.toml"}


class SpiegelError(Exception):
    def __init__(self, message, exit_code=1, status=0, code="", payload=None):
        super().__init__(message)
        self.exit_code = exit_code
        self.status = status
        self.code = code
        self.payload = payload or {}


def use_color():
    return sys.stdout.isatty() and not os.environ.get("NO_COLOR")


def colorize(text, ansi):
    if not use_color():
        return text
    return f"\033[{ansi}m{text}\033[0m"


def fmt_bytes(n):
    n = int(n or 0)
    if n < 1024:
        return f"{n}B"
    val = n / 1024.0
    for unit in ("KB", "MB", "GB", "TB"):
        if val < 1024.0 or unit == "TB":
            return f"{val:.1f}{unit}" if val < 10 else f"{val:.0f}{unit}"
        val /= 1024.0
    return f"{n}B"


def fmt_duration_ms(ms):
    ms = int(ms or 0)
    if ms < 1000:
        return f"{ms}ms"
    sec = ms / 1000.0
    if sec < 60:
        return f"{sec:.1f}s"
    m, r = divmod(int(sec), 60)
    return f"{m}m{r:02d}s"


def fmt_relative_age(iso_ts):
    if not iso_ts:
        return ""
    try:
        dt = datetime.datetime.fromisoformat(iso_ts.replace("Z", "+00:00"))
        delta = int((datetime.datetime.now(datetime.timezone.utc) - dt).total_seconds())
        if delta < 0:
            delta = 0
        if delta < 60:
            return f"{delta}s ago"
        if delta < 3600:
            return f"{delta // 60}m ago"
        if delta < 86400:
            return f"{delta // 3600}h ago"
        return f"{delta // 86400}d ago"
    except Exception:
        return iso_ts


def render_tree_lines(entries):
    root = {}
    for e in entries:
        parts = [pt for pt in e["path"].split("/") if pt]
        node = root
        for i, pt in enumerate(parts):
            if i == len(parts) - 1:
                node[pt] = e
            else:
                if pt not in node or not isinstance(node[pt], dict) or "path" in node[pt]:
                    node[pt] = {}
                node = node[pt]

    lines = []

    def walk(node, prefix=""):
        keys = sorted(node.keys(), key=lambda k: (isinstance(node[k], dict) and "path" in node[k], k.lower()))
        for idx, k in enumerate(keys):
            is_last = idx == len(keys) - 1
            branch = "└── " if is_last else "├── "
            val = node[k]
            if isinstance(val, dict) and "path" in val:
                sz = colorize(fmt_bytes(val.get("size", 0)), "2")
                lines.append(f"{prefix}{branch}{k}  {sz}")
            else:
                lines.append(f"{prefix}{branch}{colorize(k + '/', '1;36')}")
                ext = "    " if is_last else "│   "
                walk(val, prefix + ext)

    walk(root)
    return lines


def resolve_home(explicit_home=None):
    cand = explicit_home or os.environ.get("SPIEGEL_HOME")
    if cand:
        home = Path(os.path.expanduser(cand))
    else:
        home = Path.home() / ".spiegel"
    try:
        for sub in ("bin", "state", "cache"):
            (home / sub).mkdir(parents=True, exist_ok=True)
        test_file = home / "state" / ".write_test"
        test_file.write_text("ok", encoding="utf-8")
        test_file.unlink(missing_ok=True)
        return home
    except OSError:
        fallback = Path(os.environ.get("XDG_STATE_HOME", "/tmp")) / "spiegel"
        for sub in ("bin", "state", "cache"):
            (fallback / sub).mkdir(parents=True, exist_ok=True)
        print(f"spiegel: notice: $HOME not writable, using {fallback}", file=sys.stderr)
        return fallback


def project_hash(url, root_dir):
    h = hashlib.sha256(f"{url.rstrip('/')}\n{os.path.realpath(root_dir)}".encode("utf-8")).hexdigest()
    return h[:16]


def dir_hash(root_dir):
    return hashlib.sha256(os.path.realpath(root_dir).encode("utf-8")).hexdigest()[:16]


def load_saved_url(home, root_dir):
    meta_file = home / "state" / f"{dir_hash(root_dir)}.meta.json"
    if meta_file.exists():
        try:
            data = json.loads(meta_file.read_text(encoding="utf-8"))
            return data.get("url", "")
        except Exception:
            return ""
    return ""


def save_dir_meta(home, root_dir, url, manifest_etag=""):
    meta_file = home / "state" / f"{dir_hash(root_dir)}.meta.json"
    payload = {"url": url.rstrip("/"), "manifest_etag": manifest_etag, "updated_at": time.time()}
    atomic_write_bytes(meta_file, json.dumps(payload, indent=2).encode("utf-8"), 0o600)


def load_dir_meta(home, root_dir):
    meta_file = home / "state" / f"{dir_hash(root_dir)}.meta.json"
    if meta_file.exists():
        try:
            return json.loads(meta_file.read_text(encoding="utf-8"))
        except Exception:
            return {}
    return {}


def load_saved_session(home):
    sess_file = home / "session.json"
    if sess_file.exists():
        try:
            data = json.loads(sess_file.read_text(encoding="utf-8"))
            if isinstance(data, dict):
                return data
        except Exception:
            return {}
    return {}


def save_session(home, url="", token="", task_id=""):
    cur = load_saved_session(home)
    if url:
        cur["url"] = url.rstrip("/")
    if token:
        cur["token"] = token
    if task_id:
        cur["task_id"] = task_id
    cur["updated_at"] = time.time()
    atomic_write_bytes(home / "session.json", json.dumps(cur, indent=2).encode("utf-8"), 0o600)


def atomic_write_bytes(dst_path, data, mode=0o644):
    dst = Path(dst_path)
    dst.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=".spiegel-", suffix=".tmp", dir=str(dst.parent))
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(data)
            f.flush()
        os.chmod(tmp_name, mode)
        os.replace(tmp_name, str(dst))
    except Exception:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise


def norm_mode(st_mode):
    return "0755" if (st_mode & 0o100) else "0644"


def parse_mode_str(s):
    try:
        val = int(s, 8)
        return 0o755 if (val & 0o100) else 0o644
    except Exception:
        return 0o644


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        while True:
            chunk = f.read(CHUNK_SIZE)
            if not chunk:
                break
            h.update(chunk)
    return h.hexdigest()


def match_glob(pattern, name):
    pattern = pattern.lstrip("./")
    name = name.lstrip("./")
    if "**" not in pattern:
        return fnmatch.fnmatchcase(name, pattern)
    return _match_doublestar(pattern.split("/"), name.split("/"))


def _match_doublestar(pat_parts, name_parts):
    pi = ni = 0
    while pi < len(pat_parts):
        if pat_parts[pi] == "**":
            while pi + 1 < len(pat_parts) and pat_parts[pi + 1] == "**":
                pi += 1
            if pi == len(pat_parts) - 1:
                return True
            for k in range(ni, len(name_parts) + 1):
                if _match_doublestar(pat_parts[pi + 1:], name_parts[k:]):
                    return True
            return False
        if ni >= len(name_parts):
            return False
        if not fnmatch.fnmatchcase(name_parts[ni], pat_parts[pi]):
            return False
        pi += 1
        ni += 1
    return ni == len(name_parts)


def compile_rule(raw, tier, security, source, line):
    pat = raw.rstrip("\r\n")
    neg = False
    if pat.startswith("!"):
        neg = True
        pat = pat[1:]
    elif pat.startswith(r"\!") or pat.startswith(r"\#"):
        pat = pat[1:]
    dir_only = pat.endswith("/")
    if dir_only:
        pat = pat[:-1]
    anchored = "/" in pat
    if pat.startswith("/"):
        pat = pat[1:]
    return {
        "raw": raw, "pattern": pat, "negated": neg, "dir_only": dir_only,
        "anchored": anchored, "tier": tier, "security": security,
        "source": source, "line": line,
    }


def rule_matches(rule, rel_path, is_dir):
    if rule["dir_only"] and not is_dir:
        return False
    if rule["anchored"]:
        return match_glob(rule["pattern"], rel_path)
    base = rel_path.rsplit("/", 1)[-1]
    if match_glob(rule["pattern"], base):
        return True
    if "**" in rule["pattern"]:
        return match_glob(rule["pattern"], rel_path)
    return False


def rule_matches_with_ancestors(rule, rel_path, is_dir):
    if rule_matches(rule, rel_path, is_dir):
        return True
    parts = rel_path.split("/")
    for i in range(1, len(parts)):
        if rule_matches(rule, "/".join(parts[:i]), True):
            return True
    return False


class IgnoreMatcher:
    def __init__(self, root_dir, cache_ignore_file=None):
        self.root_dir = Path(root_dir)
        self.tier1 = [compile_rule(p, 1, False, "tier1:mandatory", i + 1) for i, p in enumerate(TIER1_PATTERNS)]
        self.tier2_sec = [compile_rule(p, 2, True, "tier2:security", i + 1) for i, p in enumerate(TIER2_SECURITY_PATTERNS)]
        self.tier2_def = [compile_rule(p, 2, False, "tier2:default", i + 1) for i, p in enumerate(TIER2_DEFAULT_PATTERNS)]
        self.tier3 = []
        visited = set()
        if (self.root_dir / ".spiegelignore").is_file():
            self._load_file(".spiegelignore", 0, visited)
        elif (self.root_dir / ".syncignore").is_file():
            self._load_file(".syncignore", 0, visited)
        elif cache_ignore_file and Path(cache_ignore_file).is_file():
            self._parse_lines(Path(cache_ignore_file).read_text(encoding="utf-8", errors="replace"), "cached:.spiegelignore", 0, visited)

    def _load_file(self, rel_path, depth, visited):
        if depth > 4:
            return
        clean = os.path.normpath(rel_path).replace("\\", "/")
        if clean.startswith("/") or clean.startswith("..") or clean in visited:
            return
        visited.add(clean)
        full = self.root_dir / clean
        if not full.is_file() or full.is_symlink():
            return
        self._parse_lines(full.read_text(encoding="utf-8", errors="replace"), clean, depth, visited)

    def _parse_lines(self, text, source, depth, visited):
        for idx, raw in enumerate(text.splitlines(), 1):
            line = raw.strip()
            if not line or line.startswith("#"):
                continue
            if line.startswith("@include "):
                inc = line[len("@include "):].strip()
                if inc:
                    self._load_file(inc, depth + 1, visited)
                continue
            self.tier3.append(compile_rule(line, 3, False, source, idx))

    def explain(self, rel_path, is_dir=False):
        rel = rel_path.lstrip("./")
        for r in self.tier1:
            if rule_matches_with_ancestors(r, rel, is_dir):
                return {"path": rel, "ignored": True, "rule": r["raw"], "source": r["source"], "line": r["line"], "tier": 1}
        sec_match = None
        for r in self.tier2_sec:
            if rule_matches_with_ancestors(r, rel, is_dir):
                sec_match = r
        if sec_match and not sec_match["negated"]:
            return {"path": rel, "ignored": True, "rule": sec_match["raw"], "source": sec_match["source"], "line": sec_match["line"], "tier": 2}
        matched = None
        for r in self.tier2_def + self.tier3:
            if rule_matches_with_ancestors(r, rel, is_dir):
                matched = r
        if matched and not matched["negated"]:
            return {"path": rel, "ignored": True, "rule": matched["raw"], "source": matched["source"], "line": matched["line"], "tier": matched["tier"]}
        return {"path": rel, "ignored": False, "rule": matched["raw"] if matched else "", "source": matched["source"] if matched else "", "line": matched["line"] if matched else 0}

    def is_ignored(self, rel_path, is_dir=False):
        return self.explain(rel_path, is_dir)["ignored"]


def filter_path(rel_path, includes=None, excludes=None):
    if includes:
        if not any(match_glob(g, rel_path) for g in includes):
            return False
    if excludes:
        if any(match_glob(g, rel_path) for g in excludes):
            return False
    return True


def load_base_manifest(state_file):
    p = Path(state_file)
    if not p.exists():
        return {}
    out = {}
    for line in p.read_text(encoding="utf-8", errors="replace").splitlines():
        if len(line) > 66 and line[64:66] == "  ":
            out[line[66:]] = line[:64]
    return out


def save_base_manifest(state_file, manifest_map):
    lines = [f"{manifest_map[k]}  {k}\n" for k in sorted(manifest_map.keys())]
    atomic_write_bytes(state_file, "".join(lines).encode("utf-8"), 0o600)


def _load_hash_cache(cache_file):
    if not cache_file:
        return {}
    try:
        data = json.loads(Path(cache_file).read_text("utf-8"))
        if isinstance(data, dict):
            return data
    except Exception:
        pass
    return {}


def _save_hash_cache(cache_file, cache_map):
    if not cache_file:
        return
    try:
        atomic_write_bytes(cache_file, json.dumps(cache_map, separators=(",", ":")).encode("utf-8"), 0o600)
    except Exception:
        pass


def scan_vm_files(root_dir, matcher, jobs=4, includes=None, excludes=None, cache_file=None):
    root = Path(root_dir)
    candidates = []
    for cur_dir, dirs, files in os.walk(root):
        rel_dir = os.path.relpath(cur_dir, root).replace("\\", "/")
        if rel_dir == ".":
            rel_dir = ""
        # Prune symlinks and ignored dirs
        kept_dirs = []
        for d in dirs:
            dp = f"{rel_dir}/{d}" if rel_dir else d
            full_d = os.path.join(cur_dir, d)
            if os.path.islink(full_d):
                continue
            if matcher.is_ignored(dp, True):
                continue
            kept_dirs.append(d)
        dirs[:] = kept_dirs
        for f in files:
            rp = f"{rel_dir}/{f}" if rel_dir else f
            full_f = os.path.join(cur_dir, f)
            if os.path.islink(full_f) or not os.path.isfile(full_f):
                continue
            if matcher.is_ignored(rp, False):
                continue
            if not filter_path(rp, includes, excludes):
                continue
            candidates.append((rp, full_f))

    results = {}
    if not candidates:
        return results

    prev_cache = _load_hash_cache(cache_file)
    next_cache = {}
    to_hash = []
    cache_dirty = False

    for rp, full_f in candidates:
        try:
            st = os.stat(full_f)
        except OSError:
            continue
        mode = norm_mode(st.st_mode)
        sig = [st.st_mtime_ns, st.st_size, mode]
        cached = prev_cache.get(rp)
        if isinstance(cached, list) and len(cached) == 4 and cached[0] == sig[0] and cached[1] == sig[1] and cached[2] == sig[2]:
            results[rp] = {"sha256": cached[3], "size": st.st_size, "mode": mode}
            next_cache[rp] = cached
        else:
            to_hash.append((rp, full_f, st.st_mtime_ns, st.st_size, mode))

    if to_hash:
        cache_dirty = True
        def _hash_one(item):
            rp, full_f, mtime_ns, size, mode = item
            digest = sha256_file(full_f)
            return rp, digest, mtime_ns, size, mode

        with ThreadPoolExecutor(max_workers=max(1, jobs)) as ex:
            futs = [ex.submit(_hash_one, it) for it in to_hash]
            for fut in as_completed(futs):
                rp, digest, mtime_ns, size, mode = fut.result()
                results[rp] = {"sha256": digest, "size": size, "mode": mode}
                next_cache[rp] = [mtime_ns, size, mode, digest]

    if cache_file and (cache_dirty or (not includes and not excludes and len(next_cache) != len(prev_cache))):
        if includes or excludes:
            merged = dict(prev_cache)
            merged.update(next_cache)
            _save_hash_cache(cache_file, merged)
        else:
            _save_hash_cache(cache_file, next_cache)
    return results


def parse_since(val):
    if not val:
        return ""
    if val.isdigit():
        return val
    m = re.fullmatch(r"(\d+)([smhdSMHD])", val.strip())
    if m:
        n = int(m.group(1))
        unit = m.group(2).lower()
        mult = {"s": 1, "m": 60, "h": 3600, "d": 86400}[unit]
        return str(int(time.time()) - n * mult)
    return val


class SpiegelClient:
    def __init__(self, args):
        self.args = args
        self.home = resolve_home(args.home)
        self.root_dir = os.path.abspath(args.dir or os.environ.get("SPIEGEL_DIR") or ".")
        saved = load_saved_session(self.home)
        url = args.url or os.environ.get("SPIEGEL_URL") or load_saved_url(self.home, self.root_dir) or saved.get("url", "")
        self.url = url.rstrip("/") if url else ""
        if args.token:
            print("spiegel: warning: passing --token on the command line exposes it in process lists; use SPIEGEL_TOKEN instead.", file=sys.stderr)
            self.token = args.token
        else:
            self.token = os.environ.get("SPIEGEL_TOKEN") or saved.get("token", "")
        self.task_id = args.task_id or os.environ.get("SPIEGEL_TASK_ID") or saved.get("task_id", "")
        self.jobs = max(1, int(args.jobs or os.environ.get("SPIEGEL_JOBS") or 4))
        self.retries = max(0, int(args.retries if args.retries is not None else (os.environ.get("SPIEGEL_RETRIES") or 3)))
        self.timeout = max(1, int(args.timeout or os.environ.get("SPIEGEL_TIMEOUT") or 30))
        if args.state_file or os.environ.get("SPIEGEL_STATE_FILE"):
            self.state_file = Path(args.state_file or os.environ["SPIEGEL_STATE_FILE"])
        else:
            ph = project_hash(self.url or "default", self.root_dir)
            self.state_file = self.home / "state" / f"{ph}.sha256"
        self.cache_ignore = self.home / "cache" / f"{dir_hash(self.root_dir)}.spiegelignore"
        self.hash_cache_file = self.home / "cache" / f"{dir_hash(self.root_dir)}.hashes.json"
        self.ttl_warned = False
        self.bytes_transferred = 0
        self.last_tx_id = ""
        self.last_request_id = ""
        self._tls_local = threading.local()
        self._parsed_url = urllib.parse.urlparse(self.url) if self.url else None
        self._use_proxy = bool(os.environ.get("HTTP_PROXY") or os.environ.get("HTTPS_PROXY") or os.environ.get("http_proxy") or os.environ.get("https_proxy"))
        self._progress_lock = threading.Lock()

    def require_auth(self):
        if not self.url:
            raise SpiegelError("SPIEGEL_URL is not set (use --url or export SPIEGEL_URL)", 1)
        if not self.token:
            raise SpiegelError("SPIEGEL_TOKEN is not set (export SPIEGEL_TOKEN=...)", 1)

    def _headers(self, extra=None, mutating=False):
        h = {
            "Authorization": f"Bearer {self.token}",
            "X-Spiegel-Client-Protocol": PROTOCOL_VERSION,
            "Accept-Encoding": "gzip",
        }
        if self.task_id:
            h["X-Spiegel-Task-Id"] = self.task_id
        if mutating and (not extra or "Idempotency-Key" not in extra):
            h["Idempotency-Key"] = f"py-{uuid.uuid4().hex}"
        if extra:
            h.update(extra)
        return h

    def _get_keepalive_conn(self):
        parsed = self._parsed_url
        if not parsed or not parsed.hostname:
            return None
        conn = getattr(self._tls_local, "conn", None)
        if conn is not None:
            return conn
        if parsed.scheme == "https":
            conn = http.client.HTTPSConnection(parsed.hostname, parsed.port or 443, timeout=self.timeout, context=ssl.create_default_context())
        else:
            conn = http.client.HTTPConnection(parsed.hostname, parsed.port or 80, timeout=self.timeout)
        self._tls_local.conn = conn
        return conn

    def _close_keepalive_conn(self):
        conn = getattr(self._tls_local, "conn", None)
        if conn is not None:
            try:
                conn.close()
            except Exception:
                pass
            self._tls_local.conn = None

    def _keepalive_roundtrip(self, method, path, body, hdrs):
        base_path = (self._parsed_url.path or "").rstrip("/")
        req_path = f"{base_path}{path}"
        req_hdrs = dict(hdrs)
        req_hdrs["Connection"] = "keep-alive"
        for reuse_try in range(2):
            conn = self._get_keepalive_conn()
            try:
                conn.request(method, req_path, body=body, headers=req_hdrs)
                resp = conn.getresponse()
                raw = resp.read()
                status = resp.status
                resp_hdrs = resp.headers
                if (resp_hdrs.get("Connection") or "").lower() == "close":
                    self._close_keepalive_conn()
                return status, resp_hdrs, raw
            except (http.client.RemoteDisconnected, http.client.CannotSendRequest, http.client.ResponseNotReady, BrokenPipeError, ConnectionResetError):
                self._close_keepalive_conn()
                if reuse_try == 1:
                    raise
            except Exception:
                self._close_keepalive_conn()
                raise

    def _progress(self, label, done, total):
        if self.args.quiet or self.args.json or not sys.stderr.isatty() or total <= 1:
            return
        with self._progress_lock:
            pct = int(done * 100 / total)
            bar_w = 18
            filled = int(pct * bar_w / 100)
            bar = "█" * filled + "░" * (bar_w - filled)
            end = "\n" if done >= total else ""
            sys.stderr.write(f"\r{label} [{bar}] {done}/{total} ({pct}%){end}")
            sys.stderr.flush()

    def request(self, method, path, body=None, headers=None, accept_304=False, raw_stream=False):
        self.require_auth()
        mutating = method in ("PUT", "DELETE", "POST")
        hdrs = self._headers(headers, mutating=mutating)
        full_url = f"{self.url}{path}"
        can_keepalive = (not raw_stream) and (not self._use_proxy) and (self._parsed_url is not None) and (self._parsed_url.scheme in ("http", "https"))

        attempt = 0
        while True:
            try:
                if can_keepalive:
                    status, resp_hdrs, raw = self._keepalive_roundtrip(method, path, body, hdrs)
                    if status >= 400 or (status == 304 and not accept_304):
                        raise urllib.error.HTTPError(full_url, status, f"HTTP {status}", resp_hdrs, io.BytesIO(raw))
                    self._check_response_headers(resp_hdrs)
                    if status == 304 and accept_304:
                        return 304, resp_hdrs, b""
                    if (resp_hdrs.get("Content-Encoding") or "").lower() == "gzip":
                        raw = gzip.decompress(raw)
                    self.bytes_transferred += len(raw) + (len(body) if isinstance(body, (bytes, bytearray)) else 0)
                    return status, resp_hdrs, raw

                req = urllib.request.Request(full_url, data=body, headers=hdrs, method=method)
                resp = urllib.request.urlopen(req, timeout=self.timeout)
                self._check_response_headers(resp.headers)
                if raw_stream:
                    return resp.status, resp.headers, resp
                raw = resp.read()
                resp.close()
                if resp.headers.get("Content-Encoding", "").lower() == "gzip":
                    raw = gzip.decompress(raw)
                self.bytes_transferred += len(raw) + (len(body) if isinstance(body, (bytes, bytearray)) else 0)
                return resp.status, resp.headers, raw
            except urllib.error.HTTPError as e:
                if e.code == 304 and accept_304:
                    self._check_response_headers(e.headers)
                    return 304, e.headers, b""
                err_body = b""
                try:
                    err_body = e.read()
                    if e.headers and e.headers.get("Content-Encoding", "").lower() == "gzip":
                        err_body = gzip.decompress(err_body)
                except Exception:
                    pass
                err_json = {}
                try:
                    err_json = json.loads(err_body.decode("utf-8", errors="replace"))
                except Exception:
                    pass
                err_obj = err_json.get("error", {}) if isinstance(err_json, dict) else {}
                err_code = err_obj.get("code", "")
                err_msg = err_obj.get("message") or f"HTTP {e.code}"
                err_hint = err_obj.get("hint", "")

                if e.code in RETRYABLE_STATUS and attempt < self.retries:
                    attempt += 1
                    retry_after = 0.0
                    if e.headers and e.headers.get("Retry-After"):
                        try:
                            retry_after = float(e.headers.get("Retry-After"))
                        except ValueError:
                            pass
                    delay = max(retry_after, (0.5 * (2 ** (attempt - 1))) + random.uniform(0, 0.25))
                    if self.args.verbose:
                        print(f"spiegel: HTTP {e.code}, retrying in {delay:.1f}s ({attempt}/{self.retries})", file=sys.stderr)
                    time.sleep(delay)
                    continue

                if e.code == 401:
                    if err_code == "TOKEN_EXPIRED":
                        raise SpiegelError(
                            f"Session expired (401 TOKEN_EXPIRED). Run 'spiegel extend +1h' or restart the daemon on your local machine.",
                            exit_code=3, status=401, code=err_code, payload=err_json,
                        )
                    raise SpiegelError(f"Authentication failed (401 {err_code}): {err_msg}", exit_code=3, status=401, code=err_code, payload=err_json)
                if e.code == 503 and err_code == "SERVICE_PAUSED":
                    raise SpiegelError("Server is paused (503 SERVICE_PAUSED). Run 'spiegel resume' locally.", exit_code=4, status=503, code=err_code, payload=err_json)
                if e.code in (409, 412):
                    msg = f"{err_code or e.code}: {err_msg}"
                    if err_hint:
                        msg += f"\nHint: {err_hint}"
                    raise SpiegelError(msg, exit_code=2, status=e.code, code=err_code, payload=err_json)
                msg = f"HTTP {e.code} {err_code}: {err_msg}"
                if err_hint:
                    msg += f" ({err_hint})"
                raise SpiegelError(msg, exit_code=1, status=e.code, code=err_code, payload=err_json)
            except (urllib.error.URLError, http.client.HTTPException, TimeoutError, OSError) as e:
                if attempt < self.retries:
                    attempt += 1
                    delay = (0.5 * (2 ** (attempt - 1))) + random.uniform(0, 0.25)
                    if self.args.verbose:
                        print(f"spiegel: network error ({e}), retrying in {delay:.1f}s ({attempt}/{self.retries})", file=sys.stderr)
                    time.sleep(delay)
                    continue
                raise SpiegelError(f"Network error: {e}", exit_code=1)

    def _check_response_headers(self, headers):
        if not headers:
            return
        req_id = headers.get("X-Spiegel-Request-Id", "")
        tx_id = headers.get("X-Spiegel-Tx-Id", "")
        if req_id:
            self.last_request_id = req_id
        if tx_id:
            self.last_tx_id = tx_id
        if self.args.verbose and (req_id or tx_id):
            print(f"spiegel: request_id={req_id} tx_id={tx_id}", file=sys.stderr)
        ttl_s = headers.get("X-Spiegel-TTL-Remaining")
        if ttl_s and not self.ttl_warned:
            try:
                rem = int(ttl_s)
                if 0 < rem < 300:
                    self.ttl_warned = True
                    print(f"spiegel: warning: server session expires in {rem}s (run 'spiegel extend' locally)", file=sys.stderr)
            except ValueError:
                pass

    def download_file_resumable(self, rel_path, expected_sha="", expected_mode="0644"):
        encoded = urllib.parse.quote(rel_path, safe="/")
        dst = Path(self.root_dir) / rel_path
        dst.parent.mkdir(parents=True, exist_ok=True)
        fd, tmp_name = tempfile.mkstemp(prefix=".spiegel-dl-", suffix=".tmp", dir=str(dst.parent))
        os.close(fd)
        try:
            offset = 0
            etag = f'"{expected_sha}"' if expected_sha else ""
            mode = parse_mode_str(expected_mode)
            for attempt in range(self.retries + 1):
                extra = {}
                if offset > 0:
                    extra["Range"] = f"bytes={offset}-"
                    if etag:
                        extra["If-Range"] = etag
                try:
                    status, hdrs, resp = self.request("GET", f"/files/{encoded}", headers=extra, raw_stream=True)
                    if hdrs.get("X-Spiegel-Mode"):
                        mode = parse_mode_str(hdrs.get("X-Spiegel-Mode"))
                    if hdrs.get("ETag"):
                        etag = hdrs.get("ETag")
                    if status == 200:
                        offset = 0
                        fmode = "wb"
                    else:
                        fmode = "ab"
                    with open(tmp_name, fmode) as out:
                        if (hdrs.get("Content-Encoding") or "").lower() == "gzip":
                            dec = zlib.decompressobj(16 + zlib.MAX_WBITS)
                            while True:
                                chunk = resp.read(CHUNK_SIZE)
                                if not chunk:
                                    break
                                self.bytes_transferred += len(chunk)
                                plain = dec.decompress(chunk)
                                if plain:
                                    out.write(plain)
                                    offset += len(plain)
                            tail = dec.flush()
                            if tail:
                                out.write(tail)
                                offset += len(tail)
                        else:
                            while True:
                                chunk = resp.read(CHUNK_SIZE)
                                if not chunk:
                                    break
                                out.write(chunk)
                                offset += len(chunk)
                                self.bytes_transferred += len(chunk)
                    resp.close()
                    os.chmod(tmp_name, mode)
                    os.replace(tmp_name, str(dst))
                    return sha256_file(dst), mode
                except (urllib.error.URLError, TimeoutError, OSError):
                    if attempt >= self.retries:
                        raise
                    time.sleep(0.5 * (2 ** attempt))
        except Exception:
            try:
                os.unlink(tmp_name)
            except OSError:
                pass
            raise

    def fetch_manifest(self, prefix="", glob_pat="", since="", etag=""):
        params = {"format": "json"}
        if prefix:
            params["prefix"] = prefix
        if glob_pat:
            params["glob"] = glob_pat
        if since:
            params["since"] = parse_since(since)
        q = urllib.parse.urlencode(params)
        hdrs = {"If-None-Match": etag} if etag else None
        status, rhdrs, body = self.request("GET", f"/manifest?{q}", headers=hdrs, accept_304=True)
        if status == 304:
            return None, rhdrs.get("ETag", etag)
        return json.loads(body.decode("utf-8")), rhdrs.get("ETag", "")

    def cache_remote_ignore(self):
        try:
            _, _, data = self.request("GET", "/files/.spiegelignore")
            atomic_write_bytes(self.cache_ignore, data, 0o600)
        except SpiegelError:
            pass

    def matcher(self):
        return IgnoreMatcher(self.root_dir, self.cache_ignore)

    # --- Subcommands ---

    def cmd_ping(self):
        t0 = time.monotonic()
        _, _, body = self.request("GET", "/health")
        ms = int((time.monotonic() - t0) * 1000)
        data = json.loads(body.decode("utf-8"))
        if str(data.get("protocol_version", "")) != PROTOCOL_VERSION:
            raise SpiegelError(
                f"Protocol version mismatch: server={data.get('protocol_version')} client={PROTOCOL_VERSION}. Run 'spiegel self-update'.",
                exit_code=1,
            )
        local_sha = sha256_file(os.path.abspath(__file__)) if os.path.isfile(__file__) else ""
        outdated = bool(local_sha and data.get("client_script_sha256") and local_sha != data.get("client_script_sha256"))
        if self.args.json:
            data["latency_ms"] = ms
            data["client_outdated"] = outdated
            print(json.dumps(data, indent=2))
            return 0
        print(f"OK ({ms}ms) project={data.get('project_name')} mode={data.get('mode')} paused={data.get('paused')} ttl={data.get('session', {}).get('ttl_remaining_seconds')}s")
        if data.get("writable_globs"):
            print(f"Writable scope: {', '.join(data['writable_globs'])}")
        if outdated:
            print("Notice: newer client.py available on server; run 'spiegel self-update'.")
        return 0

    def cmd_login(self):
        url = getattr(self.args, "login_url", "") or self.url
        tok = getattr(self.args, "login_token", "") or self.token
        tid = getattr(self.args, "login_task_id", "") or self.task_id
        if not url and not tok and not tid:
            raise SpiegelError("provide --url, --token, or --task-id (or set SPIEGEL_URL/SPIEGEL_TOKEN)", 1)
        save_session(self.home, url=url, token=tok, task_id=tid)
        print(f"Saved session credentials to {self.home / 'session.json'} (0600)")
        return 0

    def cmd_env(self):
        info = {
            "SPIEGEL_HOME": str(self.home),
            "SPIEGEL_URL": self.url or "(unset)",
            "SPIEGEL_TOKEN": f"set ({len(self.token)} chars)" if self.token else "unset",
            "SPIEGEL_DIR": self.root_dir,
            "SPIEGEL_TASK_ID": self.task_id or "(unset)",
            "SPIEGEL_STATE_FILE": str(self.state_file),
        }
        if self.args.json:
            print(json.dumps(info, indent=2))
        else:
            for k, v in info.items():
                print(f"{k}={v}")
        return 0

    def cmd_self_update(self):
        script_path = Path(os.path.abspath(__file__))
        local_sha = sha256_file(script_path)
        status, _, body = self.request("GET", "/client.py", headers={"If-None-Match": f'"{local_sha}"'}, accept_304=True)
        if status == 304:
            if not self.args.quiet:
                print("spiegel client is already up to date.")
            return 0
        compile(body.decode("utf-8"), str(script_path), "exec")
        atomic_write_bytes(script_path, body, 0o755)
        if not self.args.quiet:
            print(f"Updated {script_path} ({len(body)} bytes).")
        return 0

    def compute_3way(self, includes=None, excludes=None):
        base = load_base_manifest(self.state_file)
        vm = scan_vm_files(self.root_dir, self.matcher(), jobs=self.jobs, includes=includes, excludes=excludes, cache_file=self.hash_cache_file)
        manifest, etag = self.fetch_manifest()
        server = {}
        for f in manifest.get("files", []):
            p = f["path"]
            if filter_path(p, includes, excludes):
                server[p] = f

        all_paths = sorted(set(base.keys()) | set(vm.keys()) | set(server.keys()))
        plan = {
            "to_pull": [], "to_push": [], "to_delete_local": [],
            "to_delete_remote": [], "converged": [], "conflicts": [],
            "manifest": manifest, "etag": etag, "base": base, "vm": vm, "server": server,
        }
        for p in all_paths:
            if not filter_path(p, includes, excludes):
                continue
            b = base.get(p)
            v = vm[p]["sha256"] if p in vm else None
            s = server[p]["sha256"] if p in server else None
            if b == v == s:
                continue
            if b is not None and v == b and s is not None and s != b:
                plan["to_pull"].append(p)
            elif b is not None and s == b and v is not None and v != b:
                plan["to_push"].append(p)
            elif v == s and v is not None:
                plan["converged"].append(p)
            elif b is None and v is not None and s is None:
                plan["to_push"].append(p)
            elif b is None and v is None and s is not None:
                plan["to_pull"].append(p)
            elif b is not None and v is None and s == b:
                plan["to_delete_remote"].append(p)
            elif b is not None and v == b and s is None:
                plan["to_delete_local"].append(p)
            elif v is None and s is None:
                plan["converged"].append(p)
            else:
                plan["conflicts"].append(p)
        return plan

    def cmd_status(self):
        plan = self.compute_3way()
        out = {
            "to_pull": plan["to_pull"],
            "to_push": plan["to_push"],
            "to_delete_local": plan["to_delete_local"],
            "to_delete_remote": plan["to_delete_remote"],
            "conflicts": plan["conflicts"],
        }
        if self.args.json:
            print(json.dumps(out, indent=2))
            return 0
        if self.args.porcelain:
            for p in plan["to_pull"]:
                print(f"PULL {p}")
            for p in plan["to_push"]:
                print(f"PUSH {p}")
            for p in plan["to_delete_local"]:
                print(f"DEL_LOCAL {p}")
            for p in plan["to_delete_remote"]:
                print(f"DEL_REMOTE {p}")
            for p in plan["conflicts"]:
                print(f"CONFLICT {p}")
            return 0
        if not any(out.values()):
            print("Up to date.")
            return 0
        for label, key, ansi in [
            ("Pull from server", "to_pull", "32"),
            ("Push to server", "to_push", "36"),
            ("Delete locally", "to_delete_local", "33"),
            ("Delete on server", "to_delete_remote", "35"),
            ("Conflicts", "conflicts", "31"),
        ]:
            if out[key]:
                print(colorize(f"{label} ({len(out[key])}):", ansi))
                for p in out[key]:
                    print(f"  {p}")
        if out["conflicts"]:
            print(colorize("Hint: inspect with 'spiegel diff' or run 'spiegel sync --on-conflict sidecar'.", "2"))
        elif out["to_push"] or out["to_pull"] or out["to_delete_local"] or out["to_delete_remote"]:
            print(colorize("Hint: run 'spiegel sync' to synchronize.", "2"))
        return 0

    def cmd_pull(self):
        t0 = time.monotonic()
        base = load_base_manifest(self.state_file)
        is_bootstrap = self.args.full or not base
        includes = self.args.include or []
        excludes = self.args.exclude or []

        if is_bootstrap and not includes and not excludes:
            if self.args.dry_run:
                manifest, _ = self.fetch_manifest(prefix=self.args.prefix or "", since=self.args.since or "")
                print(f"Would bootstrap pull {manifest.get('file_count', 0)} files ({manifest.get('total_bytes', 0)} bytes).")
                return 0
            params = {}
            if self.args.prefix:
                params["prefix"] = self.args.prefix
            if self.args.since:
                params["since"] = parse_since(self.args.since)
            q = f"?{urllib.parse.urlencode(params)}" if params else ""
            _, _, tar_bytes = self.request("GET", f"/archive{q}")
            count = self._extract_tar_gz(tar_bytes)
            self.cache_remote_ignore()
            manifest, etag = self.fetch_manifest(prefix=self.args.prefix or "", since=self.args.since or "")
            new_base = dict(base)
            for f in manifest.get("files", []):
                if not f.get("oversized"):
                    new_base[f["path"]] = f["sha256"]
            save_base_manifest(self.state_file, new_base)
            save_dir_meta(self.home, self.root_dir, self.url, etag)
            self._emit_result({"action": "pull", "bootstrap": True, "pulled": count, "duration_ms": int((time.monotonic() - t0) * 1000)})
            return 0

        # Incremental pull
        meta = load_dir_meta(self.home, self.root_dir)
        manifest, etag = self.fetch_manifest(prefix=self.args.prefix or "", since=self.args.since or "", etag="" if (includes or excludes or self.args.force) else meta.get("manifest_etag", ""))
        if manifest is None:
            if not self.args.quiet:
                print("Already up to date (304).")
            return 0

        vm = scan_vm_files(self.root_dir, self.matcher(), jobs=self.jobs, includes=includes, excludes=excludes, cache_file=self.hash_cache_file)
        server = {f["path"]: f for f in manifest.get("files", []) if filter_path(f["path"], includes, excludes) and not f.get("oversized")}
        to_pull = []
        to_del = []
        conflicts = []

        for p, sf in server.items():
            vh = vm[p]["sha256"] if p in vm else None
            bh = base.get(p)
            if vh == sf["sha256"]:
                base[p] = sf["sha256"]
                continue
            if vh is not None and bh is not None and vh != bh and not self.args.force:
                conflicts.append(p)
            elif vh is not None and bh is None and not self.args.force:
                conflicts.append(p)
            else:
                to_pull.append(p)

        for p in list(base.keys()):
            if not filter_path(p, includes, excludes):
                continue
            if p not in server:
                vh = vm[p]["sha256"] if p in vm else None
                if vh is None:
                    del base[p]
                elif vh == base[p] or self.args.force:
                    to_del.append(p)
                else:
                    conflicts.append(p)

        if conflicts:
            for c in conflicts:
                print(f"Conflict: local modifications in {c} (use --force to overwrite or run 'spiegel sync')", file=sys.stderr)
            return 2

        if self.args.dry_run:
            for p in to_pull:
                print(f"PULL {p}")
            for p in to_del:
                print(f"DELETE_LOCAL {p}")
            return 0

        pulled = self._pull_paths(to_pull, server, base)
        for p in to_del:
            fp = Path(self.root_dir) / p
            if fp.exists():
                fp.unlink()
                self._prune_empty_dirs(fp.parent)
            base.pop(p, None)

        save_base_manifest(self.state_file, base)
        save_dir_meta(self.home, self.root_dir, self.url, etag)
        self._emit_result({"action": "pull", "pulled": pulled, "deleted": len(to_del), "duration_ms": int((time.monotonic() - t0) * 1000)})
        return 0

    def _pull_paths(self, paths, server_map, base_map):
        if not paths:
            return 0
        pulled = 0
        if len(paths) > 5:
            payload = json.dumps({"paths": paths}).encode("utf-8")
            _, _, tar_bytes = self.request("POST", "/archive/pull", body=payload, headers={"Content-Type": "application/json"})
            pulled = self._extract_tar_gz(tar_bytes)
            for p in paths:
                if p in server_map:
                    base_map[p] = server_map[p]["sha256"]
            return pulled

        with ThreadPoolExecutor(max_workers=self.jobs) as ex:
            futs = {
                ex.submit(self.download_file_resumable, p, server_map[p]["sha256"], server_map[p].get("mode", "0644")): p
                for p in paths
            }
            first_err = None
            for fut in as_completed(futs):
                p = futs[fut]
                try:
                    sha, _ = fut.result()
                    base_map[p] = sha
                    pulled += 1
                    self._progress("Pulling", pulled, len(paths))
                except Exception as e:
                    if first_err is None:
                        first_err = e
            if first_err:
                save_base_manifest(self.state_file, base_map)
                raise first_err
        return pulled

    def _extract_tar_gz(self, tar_bytes):
        count = 0
        with tarfile.open(fileobj=io.BytesIO(tar_bytes), mode="r:gz") as tf:
            for member in tf.getmembers():
                if not member.isfile():
                    continue
                rel = member.name.lstrip("./")
                if not rel or rel.startswith("/") or ".." in rel.split("/"):
                    continue
                f = tf.extractfile(member)
                if f is None:
                    continue
                data = f.read()
                mode = 0o755 if (member.mode & 0o100) else 0o644
                atomic_write_bytes(Path(self.root_dir) / rel, data, mode)
                count += 1
        return count

    def _prune_empty_dirs(self, d):
        root = Path(self.root_dir).resolve()
        cur = Path(d).resolve()
        while cur != root and str(cur).startswith(str(root) + os.sep):
            try:
                cur.rmdir()
            except OSError:
                break
            cur = cur.parent

    def cmd_push(self):
        t0 = time.monotonic()
        includes = self.args.include or []
        excludes = self.args.exclude or []
        base = load_base_manifest(self.state_file)
        vm = scan_vm_files(self.root_dir, self.matcher(), jobs=self.jobs, includes=includes, excludes=excludes, cache_file=self.hash_cache_file)

        created = [p for p in vm if p not in base and p not in PROTECTED_FILES]
        modified = [p for p in vm if p in base and vm[p]["sha256"] != base[p] and p not in PROTECTED_FILES]
        deleted = [p for p in base if p not in vm and filter_path(p, includes, excludes) and p not in PROTECTED_FILES]

        if not created and not modified and not deleted:
            if not self.args.quiet:
                print("Nothing to push.")
            return 0

        if self.args.dry_run and not self.args.bulk and len(created) + len(modified) <= 5:
            for p in created:
                print(f"CREATE {p}")
            for p in modified:
                print(f"UPDATE {p}")
            for p in deleted:
                print(f"DELETE {p}")
            return 0

        up_paths = created + modified
        if len(up_paths) > 5 or self.args.bulk:
            self._push_bulk(up_paths, vm, base, dry_run=self.args.dry_run)
        else:
            self._push_individual(created, modified, vm, base, backup=self.args.backup)

        if not self.args.dry_run:
            for p in deleted:
                encoded = urllib.parse.quote(p, safe="/")
                self.request("DELETE", f"/files/{encoded}", headers={"If-Match": f'"{base[p]}"'})
                base.pop(p, None)
            save_base_manifest(self.state_file, base)

        self._emit_result({"action": "push", "created": len(created), "updated": len(modified), "deleted": len(deleted), "duration_ms": int((time.monotonic() - t0) * 1000)})
        return 0

    def _push_individual(self, created, modified, vm, base, backup=False):
        tasks = [(p, True) for p in created] + [(p, False) for p in modified]
        first_err = None

        def _put_one(item):
            p, is_create = item
            data = (Path(self.root_dir) / p).read_bytes()
            hdrs = {
                "X-Spiegel-SHA256": vm[p]["sha256"],
                "X-Spiegel-Mode": vm[p]["mode"],
                "Content-Type": "application/octet-stream",
            }
            if is_create:
                hdrs["If-None-Match"] = "*"
            else:
                hdrs["If-Match"] = f'"{base[p]}"'
            if backup:
                hdrs["X-Spiegel-Backup"] = "true"
            encoded = urllib.parse.quote(p, safe="/")
            self.request("PUT", f"/files/{encoded}", body=data, headers=hdrs)
            return p, vm[p]["sha256"]

        with ThreadPoolExecutor(max_workers=self.jobs) as ex:
            futs = {ex.submit(_put_one, t): t[0] for t in tasks}
            for fut in as_completed(futs):
                p = futs[fut]
                try:
                    rp, sha = fut.result()
                    base[rp] = sha
                except SpiegelError as e:
                    if e.code == "PATH_IGNORED":
                        print(f"spiegel: skipped server-ignored path {p}", file=sys.stderr)
                        continue
                    if first_err is None:
                        first_err = e
        save_base_manifest(self.state_file, base)
        if first_err:
            raise first_err

    def _push_bulk(self, up_paths, vm, base, dry_run=False):
        if not up_paths:
            return
        buf = io.BytesIO()
        preconds = {p: (base[p] if p in base else None) for p in up_paths}
        with tarfile.open(fileobj=buf, mode="w:gz") as tf:
            pb = json.dumps(preconds).encode("utf-8")
            ti = tarfile.TarInfo(".spiegel-preconditions.json")
            ti.size = len(pb)
            ti.mode = 0o644
            tf.addfile(ti, io.BytesIO(pb))
            for p in up_paths:
                full = Path(self.root_dir) / p
                data = full.read_bytes()
                ti = tarfile.TarInfo(p)
                ti.size = len(data)
                ti.mode = parse_mode_str(vm[p]["mode"])
                tf.addfile(ti, io.BytesIO(data))
        q = "?mode=merge&dry_run=true" if dry_run else "?mode=merge"
        _, _, body = self.request("POST", f"/archive{q}", body=buf.getvalue(), headers={"Content-Type": "application/gzip"})
        if dry_run:
            print(body.decode("utf-8"))
            return
        for p in up_paths:
            base[p] = vm[p]["sha256"]

    def cmd_push_git(self):
        base_ref = self.args.base or "HEAD"
        res = subprocess.run(["git", "-C", self.root_dir, "diff", base_ref], capture_output=True, text=True)
        if res.returncode != 0:
            raise SpiegelError(f"git diff failed: {res.stderr.strip()}", 1)
        diff_text = res.stdout
        # Include untracked non-ignored files
        untracked = subprocess.run(["git", "-C", self.root_dir, "ls-files", "--others", "--exclude-standard"], capture_output=True, text=True)
        m = self.matcher()
        if untracked.returncode == 0:
            for rel in untracked.stdout.splitlines():
                rel = rel.strip()
                if not rel or m.is_ignored(rel, False) or rel in PROTECTED_FILES:
                    continue
                fp = Path(self.root_dir) / rel
                if fp.is_file():
                    content = fp.read_text(encoding="utf-8", errors="replace").splitlines(keepends=True)
                    diff_text += "".join(difflib.unified_diff([], content, fromfile="/dev/null", tofile=f"b/{rel}"))
        if not diff_text.strip():
            if not self.args.quiet:
                print("No git changes to push.")
            return 0
        q = "?dry_run=true" if self.args.dry_run else ""
        hdrs = {"Content-Type": "text/x-diff"}
        if self.args.backup:
            hdrs["X-Spiegel-Backup"] = "true"
        _, _, body = self.request("POST", f"/patch{q}", body=diff_text.encode("utf-8"), headers=hdrs)
        print(body.decode("utf-8"))
        return 0

    def cmd_sync(self):
        t0 = time.monotonic()
        includes = self.args.include or []
        excludes = self.args.exclude or []
        plan = self.compute_3way(includes=includes, excludes=excludes)
        base = plan["base"]
        vm = plan["vm"]
        server = plan["server"]

        if self.args.dry_run:
            print(f"{'ACTION':<14} {'PATH'}")
            for p in plan["to_pull"]:
                print(f"{'PULL':<14} {p}")
            for p in plan["to_push"]:
                print(f"{'PUSH':<14} {p}")
            for p in plan["to_delete_local"]:
                print(f"{'DEL_LOCAL':<14} {p}")
            for p in plan["to_delete_remote"]:
                print(f"{'DEL_REMOTE':<14} {p}")
            for p in plan["conflicts"]:
                print(f"{'CONFLICT':<14} {p}")
            return 2 if plan["conflicts"] else 0

        strategy = self.args.on_conflict or "abort"
        if plan["conflicts"] and strategy == "abort":
            for c in plan["conflicts"]:
                print(f"CONFLICT: {c} (run 'spiegel diff {c}' or re-run with --on-conflict sidecar|interactive|keep-vm|take-server)", file=sys.stderr)
            return 2

        # Resolve conflicts per strategy
        for c in list(plan["conflicts"]):
            choice = strategy
            if strategy == "interactive":
                choice = self._prompt_conflict(c)
                if choice == "abort":
                    return 2
            if choice == "sidecar":
                if c in vm:
                    ts = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%d-%H%M%S")
                    stem, ext = os.path.splitext(c)
                    sidecar = f"{stem}.spiegel-conflict-{ts}{ext}"
                    data = (Path(self.root_dir) / c).read_bytes()
                    encoded = urllib.parse.quote(sidecar, safe="/")
                    self.request("PUT", f"/files/{encoded}", body=data, headers={"If-None-Match": "*", "X-Spiegel-SHA256": vm[c]["sha256"]})
                    atomic_write_bytes(Path(self.root_dir) / sidecar, data, parse_mode_str(vm[c]["mode"]))
                    base[sidecar] = vm[c]["sha256"]
                if c in server:
                    plan["to_pull"].append(c)
            elif choice == "keep-vm":
                if c in vm:
                    data = (Path(self.root_dir) / c).read_bytes()
                    hdrs = {"X-Spiegel-SHA256": vm[c]["sha256"], "X-Spiegel-Mode": vm[c]["mode"], "X-Spiegel-Backup": "true"}
                    if c in server:
                        hdrs["If-Match"] = f'"{server[c]["sha256"]}"'
                    else:
                        hdrs["If-None-Match"] = "*"
                    self.request("PUT", f"/files/{urllib.parse.quote(c, safe='/')}", body=data, headers=hdrs)
                    base[c] = vm[c]["sha256"]
                elif c in server:
                    self.request("DELETE", f"/files/{urllib.parse.quote(c, safe='/')}", headers={"If-Match": f'"{server[c]["sha256"]}"'})
                    base.pop(c, None)
            elif choice == "take-server":
                if c in server:
                    plan["to_pull"].append(c)
                else:
                    fp = Path(self.root_dir) / c
                    if fp.exists():
                        fp.unlink()
                    base.pop(c, None)

        # Converged entries
        for p in plan["converged"]:
            if p in server:
                base[p] = server[p]["sha256"]
            else:
                base.pop(p, None)

        # Pulls
        pulled = self._pull_paths(plan["to_pull"], server, base)

        # Local deletes
        for p in plan["to_delete_local"]:
            fp = Path(self.root_dir) / p
            if fp.exists():
                fp.unlink()
                self._prune_empty_dirs(fp.parent)
            base.pop(p, None)

        # Pushes
        created = [p for p in plan["to_push"] if p not in base and p not in PROTECTED_FILES]
        modified = [p for p in plan["to_push"] if p in base and p not in PROTECTED_FILES]
        if len(created) + len(modified) > 5:
            self._push_bulk(created + modified, vm, base)
        elif created or modified:
            self._push_individual(created, modified, vm, base)

        # Remote deletes
        for p in plan["to_delete_remote"]:
            if p in PROTECTED_FILES:
                continue
            self.request("DELETE", f"/files/{urllib.parse.quote(p, safe='/')}", headers={"If-Match": f'"{base[p]}"'})
            base.pop(p, None)

        save_base_manifest(self.state_file, base)
        save_dir_meta(self.home, self.root_dir, self.url, plan["etag"])
        self._emit_result({
            "action": "sync", "pulled": pulled, "pushed": len(created) + len(modified),
            "deleted_local": len(plan["to_delete_local"]), "deleted_remote": len(plan["to_delete_remote"]),
            "duration_ms": int((time.monotonic() - t0) * 1000),
        })
        return 0

    def _prompt_conflict(self, path):
        while True:
            ans = input(f"Conflict on {path}: [k]eep VM / [t]ake server / [s]idecar / [d]iff / [a]bort? ").strip().lower()
            if ans == "k":
                return "keep-vm"
            if ans == "t":
                return "take-server"
            if ans == "s":
                return "sidecar"
            if ans == "d":
                self._print_diff_for_paths([path])
            elif ans == "a":
                return "abort"

    def cmd_watch(self):
        mode = self.args.mode or "pull"
        interval = max(1, int(self.args.interval or 2))
        exec_cmd = self.args.exec_cmd
        self.require_auth()

        def _on_remote_change():
            self.args.full = False
            self.args.dry_run = False
            self.args.prefix = ""
            self.args.since = ""
            self.args.include = []
            self.args.exclude = []
            self.args.force = False
            self.args.on_conflict = "abort"
            if mode == "sync":
                self.cmd_sync()
            else:
                self.cmd_pull()
            if exec_cmd:
                subprocess.run(exec_cmd, shell=True, cwd=self.root_dir)

        backoff = 1.0
        while True:
            try:
                req = urllib.request.Request(f"{self.url}/events", headers=self._headers())
                with urllib.request.urlopen(req, timeout=60) as resp:
                    backoff = 1.0
                    ev_type = ""
                    for raw_line in resp:
                        line = raw_line.decode("utf-8", errors="replace").rstrip("\r\n")
                        if line.startswith("event:"):
                            ev_type = line[6:].strip()
                        elif line.startswith("data:") and ev_type in ("change", "delete", "resync"):
                            _on_remote_change()
                            ev_type = ""
            except KeyboardInterrupt:
                return 0
            except Exception:
                time.sleep(min(backoff, 10.0))
                backoff = min(backoff * 2, 10.0)
                try:
                    _on_remote_change()
                except Exception:
                    pass
                time.sleep(interval)

    def cmd_keepalive(self):
        iv = self.args.interval or "5m"
        m = re.fullmatch(r"(\d+)([smhSMH]?)", str(iv).strip())
        sec = int(m.group(1)) * {"": 1, "s": 1, "m": 60, "h": 3600}[m.group(2).lower()] if m else 300
        try:
            while True:
                _, _, body = self.request("POST", "/keepalive")
                if not self.args.quiet:
                    print(body.decode("utf-8"))
                time.sleep(max(1, sec))
        except KeyboardInterrupt:
            return 0

    def _print_diff_for_paths(self, paths, server_files=None):
        for p in paths:
            local_p = Path(self.root_dir) / p
            vm_lines = local_p.read_text(encoding="utf-8", errors="replace").splitlines(keepends=True) if local_p.exists() else []
            if server_files is not None and p not in server_files:
                srv_lines = []
            else:
                try:
                    _, _, srv_bytes = self.request("GET", f"/files/{urllib.parse.quote(p, safe='/')}")
                    srv_lines = srv_bytes.decode("utf-8", errors="replace").splitlines(keepends=True)
                except SpiegelError:
                    srv_lines = []
            if self.args.name_only:
                if vm_lines != srv_lines:
                    print(p)
                continue
            diff = list(difflib.unified_diff(srv_lines, vm_lines, fromfile=f"server/{p}", tofile=f"vm/{p}"))
            if self.args.stat:
                adds = sum(1 for l in diff if l.startswith("+") and not l.startswith("+++"))
                dels = sum(1 for l in diff if l.startswith("-") and not l.startswith("---"))
                print(f"{p} | +{adds} -{dels}")
                continue
            for line in diff:
                if line.startswith("+") and not line.startswith("+++"):
                    sys.stdout.write(colorize(line, "32"))
                elif line.startswith("-") and not line.startswith("---"):
                    sys.stdout.write(colorize(line, "31"))
                elif line.startswith("@@"):
                    sys.stdout.write(colorize(line, "36"))
                else:
                    sys.stdout.write(line)

    def cmd_diff(self):
        paths = self.args.paths
        server_files = None
        if not paths:
            plan = self.compute_3way()
            server_files = plan["server"]
            paths = sorted(set(plan["to_push"]) | set(plan["conflicts"]))
        self._print_diff_for_paths(paths, server_files=server_files)
        return 0

    def cmd_patch(self):
        src = self.args.file
        data = sys.stdin.buffer.read() if src == "-" else Path(src).read_bytes()
        q = "?dry_run=true" if self.args.dry_run else ""
        hdrs = {"Content-Type": "text/x-diff"}
        if self.args.backup:
            hdrs["X-Spiegel-Backup"] = "true"
        _, _, body = self.request("POST", f"/patch{q}", body=data, headers=hdrs)
        print(body.decode("utf-8"))
        return 0

    def cmd_mv(self):
        base = load_base_manifest(self.state_file)
        payload = {"from": self.args.src, "to": self.args.dst, "overwrite": bool(self.args.overwrite)}
        if self.args.src in base:
            payload["if_match"] = base[self.args.src]
        _, _, body = self.request("POST", "/move", body=json.dumps(payload).encode("utf-8"), headers={"Content-Type": "application/json"})
        src_p = Path(self.root_dir) / self.args.src
        dst_p = Path(self.root_dir) / self.args.dst
        if src_p.exists():
            dst_p.parent.mkdir(parents=True, exist_ok=True)
            os.replace(src_p, dst_p)
            self._prune_empty_dirs(src_p.parent)
        if self.args.src in base:
            base[self.args.dst] = base.pop(self.args.src)
            save_base_manifest(self.state_file, base)
        print(body.decode("utf-8"))
        return 0

    def cmd_cat(self):
        encoded = urllib.parse.quote(self.args.path, safe="/")
        q = f"?lines={urllib.parse.quote(self.args.lines)}" if self.args.lines else ""
        _, _, body = self.request("GET", f"/files/{encoded}{q}")
        if getattr(self.args, "number", False):
            start_no = 1
            if self.args.lines and "-" in self.args.lines:
                try:
                    start_no = max(1, int(self.args.lines.split("-", 1)[0]))
                except ValueError:
                    start_no = 1
            text = body.decode("utf-8", errors="replace")
            for idx, line in enumerate(text.splitlines(True), start=start_no):
                sys.stdout.write(f"{colorize(f'{idx:>5}', '2')}  {line}")
            return 0
        sys.stdout.buffer.write(body)
        return 0

    def cmd_head(self):
        n = max(1, int(getattr(self.args, "lines", 40) or 40))
        encoded = urllib.parse.quote(self.args.path, safe="/")
        _, _, body = self.request("GET", f"/files/{encoded}?lines=1-{n}")
        sys.stdout.buffer.write(body)
        return 0

    def cmd_tail(self):
        n = max(1, int(getattr(self.args, "lines", 40) or 40))
        encoded = urllib.parse.quote(self.args.path, safe="/")
        _, _, body = self.request("GET", f"/files/{encoded}")
        lines = body.decode("utf-8", errors="replace").splitlines(True)
        sys.stdout.write("".join(lines[-n:]))
        return 0

    def cmd_ls(self):
        params = {"depth": str(max(1, int(getattr(self.args, "depth", 1) or 1)))}
        if getattr(self.args, "prefix", ""):
            params["prefix"] = self.args.prefix
        q = f"?{urllib.parse.urlencode(params)}"
        _, _, body = self.request("GET", f"/tree{q}")
        if self.args.json:
            print(body.decode("utf-8"))
            return 0
        data = json.loads(body.decode("utf-8"))
        for e in data.get("entries", []):
            age = colorize(f"{fmt_relative_age(e.get('mtime', '')):>8}", "2")
            sz = f"{fmt_bytes(e.get('size', 0)):>8}"
            print(f"{e['mode']}  {sz}  {age}  {e['path']}")
        return 0

    def cmd_stat(self):
        payload = json.dumps({"paths": self.args.paths}).encode("utf-8")
        _, _, body = self.request("POST", "/stat", body=payload, headers={"Content-Type": "application/json"})
        print(body.decode("utf-8"))
        return 0

    def cmd_info(self):
        _, _, body = self.request("GET", "/health")
        health = json.loads(body.decode("utf-8"))
        plan = self.compute_3way()
        conflicts = sorted(str(p.relative_to(Path(self.root_dir))).replace("\\", "/") for p in Path(self.root_dir).rglob("*.spiegel-conflict-*") if p.is_file())
        summary = {
            "project": health.get("project_name"),
            "url": self.url,
            "mode": health.get("mode"),
            "paused": health.get("paused", False),
            "writable_globs": health.get("writable_globs", []),
            "ttl_remaining_seconds": (health.get("session") or {}).get("ttl_remaining_seconds", 0),
            "to_push": len(plan["to_push"]),
            "to_pull": len(plan["to_pull"]),
            "to_delete_remote": len(plan["to_delete_remote"]),
            "to_delete_local": len(plan["to_delete_local"]),
            "conflicts": len(plan["conflicts"]),
            "sidecars": len(conflicts),
        }
        if self.args.json:
            print(json.dumps(summary, indent=2))
            return 0
        status_txt = colorize("PAUSED", "1;31") if summary["paused"] else colorize("ACTIVE", "1;32")
        ttl_s = summary["ttl_remaining_seconds"]
        ttl_txt = fmt_duration_ms(ttl_s * 1000) if ttl_s and ttl_s > 0 else "unlimited"
        print(f"{colorize('spiegel', '1;36')}  project={colorize(summary['project'], '1')}  mode={colorize(summary['mode'], '33')}  status={status_txt}  ttl={ttl_txt}")
        print(f"  URL      : {self.url}")
        if summary["writable_globs"]:
            print(f"  Writable : {', '.join(summary['writable_globs'])}")
        print(f"  Sync     : push={summary['to_push']}  pull={summary['to_pull']}  del_remote={summary['to_delete_remote']}  del_local={summary['to_delete_local']}  conflicts={summary['conflicts']}  sidecars={summary['sidecars']}")
        return 0

    def cmd_recent(self):
        n = self.args.count or 20
        _, _, body = self.request("GET", f"/tree?sort=mtime&limit={n}")
        if self.args.json:
            print(body.decode("utf-8"))
            return 0
        data = json.loads(body.decode("utf-8"))
        for e in data.get("entries", []):
            age = colorize(f"{fmt_relative_age(e.get('mtime', '')):>8}", "2")
            sz = f"{fmt_bytes(e.get('size', 0)):>8}"
            print(f"{e['mtime']}  {age}  {sz}  {e['path']}")
        return 0

    def cmd_tree(self):
        params = {}
        if self.args.prefix:
            params["prefix"] = self.args.prefix
        if self.args.depth:
            params["depth"] = str(self.args.depth)
        if self.args.glob:
            params["glob"] = self.args.glob
        if self.args.sort:
            params["sort"] = self.args.sort
        q = f"?{urllib.parse.urlencode(params)}" if params else ""
        _, _, body = self.request("GET", f"/tree{q}")
        if self.args.json:
            print(body.decode("utf-8"))
            return 0
        data = json.loads(body.decode("utf-8"))
        entries = data.get("entries", [])
        if getattr(self.args, "tree_view", False):
            for line in render_tree_lines(entries):
                print(line)
            return 0
        for e in entries:
            sz = f"{fmt_bytes(e['size']):>8}" if getattr(self.args, "human", False) else f"{e['size']:>10}"
            print(f"{e['mode']} {sz} {e['mtime']} {e['path']}")
        return 0

    def cmd_search(self):
        params = {"q": self.args.query}
        if self.args.regex:
            params["regex"] = "true"
        if self.args.ignore_case:
            params["case_insensitive"] = "true"
        if self.args.context:
            params["context"] = str(self.args.context)
        if self.args.prefix:
            params["prefix"] = self.args.prefix
        if self.args.glob:
            params["glob"] = self.args.glob
        if self.args.files_only:
            params["files_only"] = "true"
        _, _, body = self.request("GET", f"/search?{urllib.parse.urlencode(params)}")
        if self.args.json:
            print(body.decode("utf-8"))
            return 0
        data = json.loads(body.decode("utf-8"))
        q_pat = None
        if use_color() and not self.args.files_only:
            try:
                flags = re.IGNORECASE if self.args.ignore_case else 0
                q_pat = re.compile(self.args.query if self.args.regex else re.escape(self.args.query), flags)
            except re.error:
                q_pat = None
        for idx, m in enumerate(data.get("matches", [])):
            if self.args.files_only:
                print(m["path"])
                continue
            path_col = colorize(m["path"], "35")
            before = m.get("context_before") or []
            after = m.get("context_after") or []
            if idx > 0 and (before or after):
                print(colorize("--", "2"))
            start_ln = m["line"] - len(before)
            for offset, ctx_line in enumerate(before):
                print(f"{path_col}-{colorize(str(start_ln + offset), '2')}-{ctx_line}")
            text = m["text"]
            if q_pat is not None:
                text = q_pat.sub(lambda mt: colorize(mt.group(0), "1;31"), text)
            print(f"{path_col}:{colorize(str(m['line']), '32')}:{text}")
            for offset, ctx_line in enumerate(after, start=1):
                print(f"{path_col}-{colorize(str(m['line'] + offset), '2')}-{ctx_line}")
        return 0

    def cmd_conflicts(self):
        root = Path(self.root_dir)
        found = sorted(str(p.relative_to(root)).replace("\\", "/") for p in root.rglob("*.spiegel-conflict-*") if p.is_file())
        if self.args.json:
            print(json.dumps({"conflicts": found}, indent=2))
        elif not found:
            print("No conflict sidecar files.")
        else:
            for f in found:
                sz = (root / f).stat().st_size
                print(f"{f} ({sz} bytes)")
        return 0

    def cmd_resolve(self):
        root = Path(self.root_dir)
        targets = sorted(str(p.relative_to(root)).replace("\\", "/") for p in root.rglob("*.spiegel-conflict-*") if p.is_file()) if self.args.all else [self.args.path]
        for sidecar in targets:
            if not sidecar:
                continue
            m = re.match(r"^(.*)\.spiegel-conflict-\d{8}-\d{6}(.*)$", sidecar)
            orig = f"{m.group(1)}{m.group(2)}" if m else sidecar
            sp = root / sidecar
            op = root / orig
            if self.args.keep == "local" or self.args.keep == "sidecar":
                if sp.exists():
                    os.replace(sp, op)
            elif self.args.keep == "server":
                if sp.exists():
                    sp.unlink()
        print(f"Resolved {len(targets)} conflict(s).")
        return 0

    def cmd_ignore_check(self):
        m = self.matcher()
        results = [m.explain(p, p.endswith("/")) for p in self.args.paths]
        if self.args.json:
            print(json.dumps(results, indent=2))
            return 0
        for r in results:
            status = "IGNORED" if r["ignored"] else "SYNCED"
            detail = f" ({r['source']}:{r['line']} '{r['rule']}')" if r.get("rule") else ""
            print(f"{status:<8} {r['path']}{detail}")
        return 0

    def cmd_get(self):
        sha, _ = self.download_file_resumable(self.args.path)
        self._emit_result({"action": "get", "path": self.args.path, "sha256": sha})
        return 0

    def cmd_put(self):
        fp = Path(self.root_dir) / self.args.path
        data = fp.read_bytes()
        sha = hashlib.sha256(data).hexdigest()
        mode = norm_mode(fp.stat().st_mode)
        hdrs = {"X-Spiegel-SHA256": sha, "X-Spiegel-Mode": mode, "Content-Type": "application/octet-stream"}
        _, _, body = self.request("PUT", f"/files/{urllib.parse.quote(self.args.path, safe='/')}", body=data, headers=hdrs)
        print(body.decode("utf-8"))
        return 0

    def cmd_rm(self):
        _, _, body = self.request("DELETE", f"/files/{urllib.parse.quote(self.args.path, safe='/')}")
        print(body.decode("utf-8"))
        return 0

    def _emit_result(self, obj):
        obj["bytes_transferred"] = self.bytes_transferred
        if self.last_tx_id:
            obj["tx_id"] = self.last_tx_id
        if self.last_request_id:
            obj["request_id"] = self.last_request_id
        if self.args.json:
            print(json.dumps(obj, indent=2))
        elif not self.args.quiet:
            parts = []
            for k, v in obj.items():
                if k == "request_id":
                    continue
                if k == "duration_ms":
                    parts.append(f"duration={fmt_duration_ms(v)}")
                elif k == "bytes_transferred":
                    parts.append(f"bytes={fmt_bytes(v)}")
                else:
                    parts.append(f"{k}={v}")
            print("spiegel: " + " ".join(parts))


    def _detect_nix(self):
        local_bin = os.path.join(os.path.expanduser("~"), ".local", "bin")
        search_path = os.environ.get("PATH", "")
        if local_bin not in search_path.split(os.pathsep):
            search_path = f"{local_bin}{os.pathsep}{search_path}" if search_path else local_bin
        nix_bin = shutil.which("nix", path=search_path)
        ver = ""
        kind = "none"
        if nix_bin:
            try:
                res = subprocess.run([nix_bin, "--version"], capture_output=True, text=True, timeout=10)
                if res.returncode == 0:
                    ver = res.stdout.strip()
                    np_bin = os.path.join(local_bin, "nix-portable")
                    kind = "nix-portable" if (os.path.isfile(np_bin) and nix_bin.startswith(local_bin)) else "native"
            except Exception:
                pass
        conf_dir = os.path.join(os.environ.get("XDG_CONFIG_HOME") or os.path.join(os.path.expanduser("~"), ".config"), "nix")
        return {
            "installed": kind != "none",
            "kind": kind,
            "path": nix_bin or "",
            "version": ver,
            "in_path": bool(shutil.which("nix")),
            "config_exists": os.path.isfile(os.path.join(conf_dir, "nix.conf")),
            "registry_cached": os.path.isfile(os.path.join(conf_dir, "flake-registry.json")),
        }

    def cmd_nix(self):
        action = getattr(self.args, "nix_action", "status") or "status"
        force = getattr(self.args, "force", False) or action == "update"
        if action == "status":
            st = self._detect_nix()
            if self.args.json:
                print(json.dumps(st, indent=2))
                return 0 if st["installed"] else 1
            if st["installed"]:
                path_note = "" if st["in_path"] else " (add ~/.local/bin to PATH)"
                print(f"nix: installed ({st['version']}, {st['kind']}, {st['path']}){path_note}")
                return 0
            print("nix: not installed (run 'spiegel nix ensure' to install nix-portable)")
            return 1
        if action in ("ensure", "install", "update"):
            st = self._detect_nix()
            if st["installed"] and not force and not getattr(self.args, "with_example", None):
                if self.args.json:
                    print(json.dumps({"action": "noop", **st}, indent=2))
                elif not self.args.quiet:
                    print(f"nix: already installed ({st['version']}, {st['kind']})")
                return 0
            _, _, script_bytes = self.request("GET", "/install-nix.sh")
            cache_script = self.home / "cache" / "install_nix.sh"
            atomic_write_bytes(cache_script, script_bytes, 0o755)
            cmd = ["bash", str(cache_script)]
            if force:
                cmd.append("--force")
            if self.args.quiet:
                cmd.append("--quiet")
            ex_dir = getattr(self.args, "with_example", None)
            if ex_dir is not None:
                cmd.append("--with-example")
                if ex_dir:
                    cmd.append(ex_dir)
            res = subprocess.run(cmd)
            if res.returncode != 0:
                raise SpiegelError(f"Nix installation script exited with code {res.returncode}", exit_code=1)
            if self.args.json:
                print(json.dumps({"action": "installed", **self._detect_nix()}, indent=2))
            return 0
        raise SpiegelError(f"Unknown nix subcommand: {action} (expected status|ensure|update)", exit_code=1)

    def cmd_logout(self):
        sess = self.home / "session.json"
        if sess.exists():
            sess.unlink()
            if not self.args.quiet:
                print(f"Removed saved session credentials at {sess}")
        elif not self.args.quiet:
            print("No saved session credentials found.")
        return 0

    def cmd_doctor(self):
        checks = []
        ok_all = True
        sess_path = self.home / "session.json"
        checks.append({
            "name": "session",
            "status": "OK" if (self.url and self.token) else "WARN",
            "detail": f"URL={self.url or '(unset)'} token={'set' if self.token else 'unset'} ({sess_path})",
        })
        if not (self.url and self.token):
            ok_all = False
        else:
            try:
                t0 = time.monotonic()
                _, _, body = self.request("GET", "/health")
                ms = int((time.monotonic() - t0) * 1000)
                h = json.loads(body.decode("utf-8"))
                checks.append({
                    "name": "server",
                    "status": "OK" if not h.get("paused") else "WARN",
                    "detail": f"reachable ({ms}ms) project={h.get('project_name')} mode={h.get('mode')} paused={h.get('paused')}",
                })
                local_sha = sha256_file(os.path.abspath(__file__)) if os.path.isfile(__file__) else ""
                srv_sha = h.get("client_script_sha256", "")
                if local_sha and srv_sha and local_sha != srv_sha:
                    checks.append({"name": "client", "status": "WARN", "detail": "outdated client.py (run 'spiegel self-update')"})
                else:
                    checks.append({"name": "client", "status": "OK", "detail": "client.py matches server SHA-256"})
            except SpiegelError as e:
                ok_all = False
                checks.append({"name": "server", "status": "FAIL", "detail": str(e)})

        git_bin = shutil.which("git")
        checks.append({
            "name": "git",
            "status": "OK" if git_bin else "INFO",
            "detail": f"git available ({git_bin})" if git_bin else "git not found (push-git unavailable)",
        })
        nix_st = self._detect_nix()
        checks.append({
            "name": "nix",
            "status": "OK" if nix_st["installed"] else "INFO",
            "detail": f"{nix_st['version']} ({nix_st['kind']})" if nix_st["installed"] else "not installed (run 'spiegel nix ensure')",
        })
        if self.args.json:
            print(json.dumps({"ok": ok_all, "checks": checks}, indent=2))
            return 0 if ok_all else 1
        for c in checks:
            print(f"[{c['status']:<4}] {c['name']}: {c['detail']}")
        return 0 if ok_all else 1

    def cmd_find(self):
        pat = self.args.glob
        if "/" not in pat and not pat.startswith("**/"):
            pat = "**/" + pat
        params = {"glob": pat, "sort": self.args.sort}
        if self.args.prefix:
            params["prefix"] = self.args.prefix
        _, _, body = self.request("GET", "/tree?" + urllib.parse.urlencode(params))
        data = json.loads(body.decode("utf-8"))
        entries = data.get("entries", [])
        if self.args.json:
            print(json.dumps(data, indent=2))
            return 0
        if not entries:
            if not self.args.quiet:
                print(f"No files matching {self.args.glob!r}.")
            return 0
        for e in entries:
            if self.args.human:
                print(f"{fmt_bytes(e.get('size', 0)):>8}  {fmt_relative_age(e.get('mtime', '')):>8}  {e['path']}")
            else:
                print(e["path"])
        return 0

    def cmd_du(self):
        params = {}
        if self.args.prefix:
            params["prefix"] = self.args.prefix
        qs = ("?" + urllib.parse.urlencode(params)) if params else ""
        _, _, body = self.request("GET", "/tree" + qs)
        data = json.loads(body.decode("utf-8"))
        entries = data.get("entries", [])
        depth = max(1, int(getattr(self.args, "depth", 1) or 1))
        buckets = {}
        counts = {}
        total_bytes = 0
        for e in entries:
            sz = int(e.get("size", 0))
            total_bytes += sz
            parts = e["path"].split("/")
            key = "/".join(parts[:min(depth, len(parts) - 1)]) + "/" if len(parts) > 1 else "(root)"
            buckets[key] = buckets.get(key, 0) + sz
            counts[key] = counts.get(key, 0) + 1
        rows = sorted(buckets.items(), key=lambda kv: (-kv[1], kv[0]))
        if self.args.json:
            print(json.dumps({
                "total_bytes": total_bytes,
                "file_count": len(entries),
                "directories": [{"path": k, "bytes": v, "files": counts[k]} for k, v in rows],
            }, indent=2))
            return 0
        for k, v in rows:
            print(f"{fmt_bytes(v):>9}  {counts[k]:>5} files  {k}")
        print(f"{fmt_bytes(total_bytes):>9}  {len(entries):>5} files  TOTAL")
        return 0

    def cmd_wc(self):
        rel = self.args.path.lstrip("/")
        _, _, body = self.request("GET", f"/files/{urllib.parse.quote(rel, safe='/')}")
        lines = body.count(b"\n")
        if body and not body.endswith(b"\n"):
            lines += 1
        words = len(body.split())
        nbytes = len(body)
        if self.args.json:
            print(json.dumps({"path": rel, "lines": lines, "words": words, "bytes": nbytes}, indent=2))
            return 0
        print(f"{lines:>8} {words:>8} {nbytes:>10}  {rel}")
        return 0

    def cmd_verify(self):
        manifest, _ = self.fetch_manifest()
        server_files = {e["path"]: e for e in manifest.get("files", []) if not e.get("oversized")}
        vm_files = scan_vm_files(self.root_dir, self.matcher(), jobs=self.jobs, cache_file=self.hash_cache_file)
        matched = 0
        modified = []
        missing_local = []
        extra_local = []
        for p, sf in sorted(server_files.items()):
            vf = vm_files.get(p)
            if vf is None:
                missing_local.append(p)
            elif vf["sha256"] == sf["sha256"]:
                matched += 1
            else:
                modified.append(p)
        for p in sorted(vm_files.keys()):
            if p not in server_files:
                extra_local.append(p)
        clean = not (modified or missing_local or extra_local)
        if self.args.json:
            print(json.dumps({
                "clean": clean,
                "matched": matched,
                "modified": modified,
                "missing_local": missing_local,
                "extra_local": extra_local,
            }, indent=2))
            return 0 if clean else 1
        status = colorize("OK", "32") if clean else colorize("DRIFT", "33")
        print(f"verify: {status}  matched={matched}  modified={len(modified)}  missing={len(missing_local)}  extra={len(extra_local)}")
        for p in modified:
            print(f"  M  {p}")
        for p in missing_local:
            print(f"  -  {p}  (missing locally)")
        for p in extra_local:
            print(f"  +  {p}  (local only)")
        return 0 if clean else 1

    def cmd_touch(self):
        rel = self.args.path.lstrip("/")
        empty_sha = hashlib.sha256(b"").hexdigest()
        hdrs = {
            "X-Spiegel-SHA256": empty_sha,
            "X-Spiegel-Mode": "0644",
            "Content-Type": "application/octet-stream",
        }
        if not self.args.force:
            hdrs["If-None-Match"] = "*"
        _, _, body = self.request("PUT", f"/files/{urllib.parse.quote(rel, safe='/')}", body=b"", headers=hdrs)
        if self.args.json:
            print(body.decode("utf-8"))
        elif not self.args.quiet:
            print(f"touched {rel}")
        return 0

    def cmd_cp(self):
        src_rel = self.args.src.lstrip("/")
        dst_rel = self.args.dst.lstrip("/")
        _, rh, data = self.request("GET", f"/files/{urllib.parse.quote(src_rel, safe='/')}")
        mode = rh.get("x-spiegel-mode", "0644")
        sha = hashlib.sha256(data).hexdigest()
        hdrs = {
            "X-Spiegel-SHA256": sha,
            "X-Spiegel-Mode": mode,
            "Content-Type": "application/octet-stream",
        }
        if not self.args.overwrite:
            hdrs["If-None-Match"] = "*"
        _, _, body = self.request("PUT", f"/files/{urllib.parse.quote(dst_rel, safe='/')}", body=data, headers=hdrs)
        if self.args.json:
            print(body.decode("utf-8"))
        elif not self.args.quiet:
            print(f"copied {src_rel} -> {dst_rel} ({fmt_bytes(len(data))})")
        return 0

def build_parser():
    p = argparse.ArgumentParser(prog="spiegel", description="spiegel zero-install sync CLI client")
    p.add_argument("--home", default=None)
    p.add_argument("--url", default=None)
    p.add_argument("--token", default=None)
    p.add_argument("--dir", default=None)
    p.add_argument("--task-id", default=None)
    p.add_argument("--state-file", default=None)
    p.add_argument("-j", "--jobs", type=int, default=None)
    p.add_argument("--retries", type=int, default=None)
    p.add_argument("--timeout", type=int, default=None)
    p.add_argument("--json", action="store_true")
    p.add_argument("--porcelain", action="store_true")
    p.add_argument("-q", "--quiet", action="store_true")
    p.add_argument("-v", "--verbose", action="store_true")

    sub = p.add_subparsers(dest="cmd", required=True)
    sub.add_parser("ping")
    sub.add_parser("health")
    sub.add_parser("info")
    sub.add_parser("summary")
    sub.add_parser("env")
    sp_login = sub.add_parser("login")
    sp_login.add_argument("--url", dest="login_url", default="")
    sp_login.add_argument("--token", dest="login_token", default="")
    sp_login.add_argument("--task-id", dest="login_task_id", default="")
    sub.add_parser("self-update")
    sub.add_parser("status")

    sp = sub.add_parser("pull")
    sp.add_argument("--full", action="store_true")
    sp.add_argument("--dry-run", action="store_true")
    sp.add_argument("--prefix", default="")
    sp.add_argument("--include", action="append", default=[])
    sp.add_argument("--exclude", action="append", default=[])
    sp.add_argument("--since", default="")
    sp.add_argument("--force", action="store_true")

    sp = sub.add_parser("push")
    sp.add_argument("--dry-run", action="store_true")
    sp.add_argument("--bulk", action="store_true")
    sp.add_argument("--backup", action="store_true")
    sp.add_argument("--include", action="append", default=[])
    sp.add_argument("--exclude", action="append", default=[])

    sp = sub.add_parser("push-git")
    sp.add_argument("--base", default="HEAD")
    sp.add_argument("--dry-run", action="store_true")
    sp.add_argument("--backup", action="store_true")

    sp = sub.add_parser("sync")
    sp.add_argument("--dry-run", action="store_true")
    sp.add_argument("--include", action="append", default=[])
    sp.add_argument("--exclude", action="append", default=[])
    sp.add_argument("--on-conflict", choices=["abort", "sidecar", "interactive", "keep-vm", "take-server"], default="abort")

    sp = sub.add_parser("watch")
    sp.add_argument("--mode", choices=["pull", "sync"], default="pull")
    sp.add_argument("--interval", type=int, default=2)
    sp.add_argument("--exec", dest="exec_cmd", default="")

    sp = sub.add_parser("keepalive")
    sp.add_argument("--interval", default="5m")

    sp = sub.add_parser("diff")
    sp.add_argument("paths", nargs="*")
    sp.add_argument("--stat", action="store_true")
    sp.add_argument("--name-only", action="store_true")

    sp = sub.add_parser("patch")
    sp.add_argument("file")
    sp.add_argument("--dry-run", action="store_true")
    sp.add_argument("--backup", action="store_true")

    sp = sub.add_parser("mv")
    sp.add_argument("src")
    sp.add_argument("dst")
    sp.add_argument("--overwrite", action="store_true")

    sp = sub.add_parser("cat")
    sp.add_argument("path")
    sp.add_argument("--lines", default="")
    sp.add_argument("-n", "--number", action="store_true")

    sp = sub.add_parser("head")
    sp.add_argument("path")
    sp.add_argument("-n", "--lines", type=int, default=40)

    sp = sub.add_parser("tail")
    sp.add_argument("path")
    sp.add_argument("-n", "--lines", type=int, default=40)

    sp = sub.add_parser("ls")
    sp.add_argument("prefix", nargs="?", default="")
    sp.add_argument("--depth", type=int, default=1)

    sp = sub.add_parser("stat")
    sp.add_argument("paths", nargs="+")

    sp = sub.add_parser("recent")
    sp.add_argument("count", nargs="?", type=int, default=20)

    sp = sub.add_parser("tree")
    sp.add_argument("prefix", nargs="?", default="")
    sp.add_argument("--depth", type=int, default=0)
    sp.add_argument("--glob", default="")
    sp.add_argument("--sort", choices=["path", "mtime", "size"], default="path")
    sp.add_argument("-T", "--tree", dest="tree_view", action="store_true")
    sp.add_argument("-H", "--human", action="store_true")

    sp = sub.add_parser("search")
    sp.add_argument("query")
    sp.add_argument("--regex", action="store_true")
    sp.add_argument("-i", "--ignore-case", action="store_true")
    sp.add_argument("-C", "--context", type=int, default=0)
    sp.add_argument("--prefix", default="")
    sp.add_argument("--glob", default="")
    sp.add_argument("--files-only", action="store_true")

    sub.add_parser("conflicts")
    sp = sub.add_parser("resolve")
    sp.add_argument("path", nargs="?", default="")
    sp.add_argument("--all", action="store_true")
    sp.add_argument("--keep", choices=["local", "server", "sidecar"], required=True)

    sp = sub.add_parser("ignore-check")
    sp.add_argument("paths", nargs="+")

    sp = sub.add_parser("get")
    sp.add_argument("path")
    sp = sub.add_parser("put")
    sp.add_argument("path")
    sp = sub.add_parser("rm")
    sp.add_argument("path")

    sub.add_parser("logout")
    sub.add_parser("doctor")

    sp = sub.add_parser("find")
    sp.add_argument("glob")
    sp.add_argument("--prefix", default="")
    sp.add_argument("--sort", choices=["path", "mtime", "size"], default="path")
    sp.add_argument("-H", "--human", action="store_true")

    sp = sub.add_parser("du")
    sp.add_argument("prefix", nargs="?", default="")
    sp.add_argument("--depth", type=int, default=1)

    sp = sub.add_parser("nix")
    sp.add_argument("nix_action", nargs="?", choices=["status", "ensure", "install", "update"], default="status")
    sp.add_argument("--force", action="store_true")
    sp.add_argument("--with-example", nargs="?", const="", default=None)

    sp = sub.add_parser("wc")
    sp.add_argument("path")

    sp = sub.add_parser("grep")
    sp.add_argument("query")
    sp.add_argument("--regex", action="store_true")
    sp.add_argument("-i", "--ignore-case", action="store_true")
    sp.add_argument("-C", "--context", type=int, default=0)
    sp.add_argument("--prefix", default="")
    sp.add_argument("--glob", default="")
    sp.add_argument("--files-only", action="store_true")

    sub.add_parser("verify")
    sub.add_parser("check")

    sp = sub.add_parser("touch")
    sp.add_argument("path")
    sp.add_argument("--force", action="store_true")

    sp = sub.add_parser("cp")
    sp.add_argument("src")
    sp.add_argument("dst")
    sp.add_argument("--overwrite", action="store_true")
    return p


def main(argv=None):
    args = build_parser().parse_args(argv)
    client = SpiegelClient(args)
    dispatch = {
        "ping": client.cmd_ping,
        "health": client.cmd_ping,
        "info": client.cmd_info,
        "summary": client.cmd_info,
        "env": client.cmd_env,
        "login": client.cmd_login,
        "self-update": client.cmd_self_update,
        "status": client.cmd_status,
        "pull": client.cmd_pull,
        "push": client.cmd_push,
        "push-git": client.cmd_push_git,
        "sync": client.cmd_sync,
        "watch": client.cmd_watch,
        "keepalive": client.cmd_keepalive,
        "diff": client.cmd_diff,
        "patch": client.cmd_patch,
        "mv": client.cmd_mv,
        "cat": client.cmd_cat,
        "head": client.cmd_head,
        "tail": client.cmd_tail,
        "ls": client.cmd_ls,
        "stat": client.cmd_stat,
        "recent": client.cmd_recent,
        "tree": client.cmd_tree,
        "search": client.cmd_search,
        "conflicts": client.cmd_conflicts,
        "resolve": client.cmd_resolve,
        "ignore-check": client.cmd_ignore_check,
        "get": client.cmd_get,
        "put": client.cmd_put,
        "rm": client.cmd_rm,
        "logout": client.cmd_logout,
        "doctor": client.cmd_doctor,
        "find": client.cmd_find,
        "du": client.cmd_du,
        "nix": client.cmd_nix,
        "wc": client.cmd_wc,
        "grep": client.cmd_search,
        "verify": client.cmd_verify,
        "check": client.cmd_verify,
        "touch": client.cmd_touch,
        "cp": client.cmd_cp,
    }
    try:
        return dispatch[args.cmd]()
    except SpiegelError as e:
        print(f"spiegel: {e}", file=sys.stderr)
        return e.exit_code


if __name__ == "__main__":
    sys.exit(main())
