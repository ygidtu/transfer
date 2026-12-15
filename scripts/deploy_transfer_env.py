#!/usr/bin/env python3
"""One-click deploy & management of a multi-protocol transfer test environment over SSH.

Target box is configured via TRANSFER_TEST_HOST / TRANSFER_TEST_USER / TRANSFER_TEST_BASE env vars
(or --host/--user/--base); nothing about any specific machine is hardcoded here on purpose.

Deployed layout under the chosen base directory:

    files/            deterministic test data + manifest.json (md5/size per file)
    servers/          uploaded server scripts (gen_files.py, ftp_server.py)
    pid/  logs/       runtime artifacts — nothing outside BASE is ever touched

Protocols:
    FTP   pyftpdlib on :2121      (pip --user auto-attempted; skipped gracefully if unavailable)
    HTTP  python3 -m http.server  on :8081 serving files/
    SFTP  the remote sshd itself — no extra process, exercised via sftp:// URIs

Subcommands: deploy | start | stop | status | smoke | clean
Manual-verification playbook: scripts/testenv/README.md

Login uses system ssh/scp (agent and ~/.ssh/config honoured); pass --key/--port as needed.
"""

import argparse
import hashlib
import json
import os
import subprocess
import sys
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))
TESTENV_DIR = os.path.join(HERE, "testenv")

# Target box identity is deliberately NOT hardcoded (privacy: internal hosts/usernames must not
# enter version control). Provide via environment or flags:
#   TRANSFER_TEST_HOST / TRANSFER_TEST_USER / TRANSFER_TEST_BASE  (or --host/--user/--base)
DEFAULT_HOST = os.environ.get("TRANSFER_TEST_HOST", "")
DEFAULT_USER = os.environ.get("TRANSFER_TEST_USER", "")
DEFAULT_BASE = os.environ.get("TRANSFER_TEST_BASE", "/srv/transfer_test")
FTP_PORT, HTTP_PORT = 2121, 8081
FTP_USER, FTP_PASS = "test", "test"  # throwaway fixture credentials for the ephemeral test server only


def require_target(host: str, user: str) -> tuple:
    if not host or not user:
        raise SystemExit(
            "no target configured: set TRANSFER_TEST_HOST/TRANSFER_TEST_USER env vars "
            "(recommended, keeps box identity out of the repo) or pass --host/--user explicitly"
        )
    return host, user


class Remote:
    """Thin wrapper over system ssh/scp so ~/.ssh/config and agents keep working."""

    def __init__(self, host, user=None, key=None, port=None, base=DEFAULT_BASE, dry=False):
        self.target = f"{user}@{host}" if user else host
        self.base = base.rstrip("/")
        self.dry = dry
        opts = ["ssh"]
        if port:
            opts += ["-p", str(port)]
        if key:
            opts += ["-i", os.path.expanduser(key), "-o", "IdentitiesOnly=yes"]
        self._opts = opts

    def run(self, cmd, attempts=3):
        """Execute remotely via bash-stdin (immune to remote login-shell quirks like zsh nomatch).

        ssh transport failures (rc=255: reset/broken pipe/kex — this test link is known to flap)
        are retried with a short backoff; commands here are written to be safely re-runnable.
        """
        if self.dry:
            print(f"[dry-run] ssh {self.target} -- {cmd.splitlines()[0]} ...")
            return ""
        last = None
        for i in range(attempts):
            r = subprocess.run(self._opts + [self.target, "bash -s"], input=cmd, capture_output=True, text=True)
            if r.returncode == 0:
                return r.stdout
            last = r
            transport_flap = r.returncode == 255 or "Connection reset" in (r.stderr or "") \
                or "Broken pipe" in (r.stderr or "")
            if not transport_flap or i == attempts - 1:
                break
            print(f"[retry {i + 1}/{attempts}] ssh transport dropped, backing off ...", file=sys.stderr)
            time.sleep(2 * (i + 1))
        raise RuntimeError(f"remote command failed ({last.returncode}):\n{cmd}\n--- stderr ---\n{last.stderr}")

    def upload(self, name):
        src = os.path.join(TESTENV_DIR, name)
        dest = f"{self.target}:{self.base}/servers/{name}"
        print(f"[upload] {src} -> {dest}")
        if self.dry:
            return
        scp_opts = ["scp", "-q"] + [o for o in self._opts[1:] if o != "ssh"]
        subprocess.run(scp_opts + [src, dest], check=True)


def remote_of(a):
    require_target(a.host, a.user)  # 未配置目标机时给出明确指引而不是连到空主机名
    return Remote(a.host, a.user, a.key, a.port, a.base, getattr(a, "dry_run", False))


# --------------------------------------------------------------------------- servers

START_SNIPPET = r"""
startftp() {
  pf={base}/pid/ftp.pid
  if [ -f "$pf" ] && kill -0 "$(cat $pf)" 2>/dev/null; then echo "ftp: already running (pid $(cat $pf))"; return; fi
  nohup {ftpbin} {base}/servers/ftp_server.py --root {base}/files --port {ftpport} \
      --user {ftpuser} --password {ftppass} >>{base}/logs/ftp.log 2>&1 &
  echo $! >"$pf"; sleep 0.5
  kill -0 "$(cat $pf)" 2>/dev/null && echo "ftp: started (pid $(cat $pf))" || { echo "ftp: FAILED to start, see logs/ftp.log"; cat {base}/logs/ftp.log | tail -3; }
}
starthttp() {
  pf={base}/pid/http.pid
  if [ -f "$pf" ] && kill -0 "$(cat $pf)" 2>/dev/null; then echo "http: already running (pid $(cat $pf))"; return; fi
  nohup python3 -m http.server {httpport} --directory {base}/files \
      >>{base}/logs/http.log 2>&1 &
  echo $! >"$pf"; sleep 0.5
  kill -0 "$(cat $pf)" 2>/dev/null && echo "http: started (pid $(cat $pf))" || { echo "http: FAILED to start, see logs/http.log"; tail -3 {base}/logs/http.log; }
}
"""


def start_servers(r, with_ftp=True, restart=False, ftpbin="python3"):
    if restart:
        stop_servers(r)
    snippet = (START_SNIPPET
               .replace("{base}", r.base).replace("{ftpport}", str(FTP_PORT))
               .replace("{ftpuser}", FTP_USER).replace("{ftppass}", FTP_PASS)
               .replace("{httpport}", str(HTTP_PORT)).replace("{ftpbin}", ftpbin))
    calls = []
    if with_ftp:
        calls.append("startftp")
    calls.append("starthttp")
    print(r.run(snippet + "\n" + "; ".join(calls), ).strip() or "(servers already up)")


def stop_servers(r):
    out = r.run(f"for p in {r.base}/pid/*.pid; do [ -f \"$p\" ] && kill $(cat $p) 2>/dev/null "
                f"&& echo stopped $(basename $p); done; rm -f {r.base}/pid/*.pid; true")
    print(out.strip() or "(nothing to stop)")


def show_status(r):
    out = r.run(
        'for f in %s/pid/*.pid; do [ -f "$f" ] || continue; pid=$(cat "$f"); name=$(basename "$f" .pid);'
        ' if kill -0 "$pid" 2>/dev/null; then echo "$name: RUNNING (pid $pid)";'
        ' else echo "$name: DEAD (stale pidfile)"; fi; done; true' % r.base)
    print(out.strip() or "(no servers registered)")


# --------------------------------------------------------------------------- commands

def cmd_deploy(a):
    r = remote_of(a)
    print("== 1/5 layout ==")
    print(r.run(f"mkdir -p {r.base}/files {r.base}/servers {r.base}/pid {r.base}/logs "
                f"&& df -h {r.base} | tail -1").strip())

    print("== 2/5 upload server scripts ==")
    for name in ("gen_files.py", "ftp_server.py"):
        r.upload(name)

    print("== 3/5 python & pyftpdlib bootstrap (best-effort) ==")
    print(r.run("python3 --version").strip())
    # 引导链：系统解释器可直接import → 用$BASE/.venv装一份（隔离、不动系统）→ 都没有则跳过FTP
    probe = r.run(
        "if python3 -c 'import pyftpdlib' 2>/dev/null; then echo FTPBIN=python3; "
        "elif [ -x {base}/.venv/bin/python ] && {base}/.venv/bin/python -c 'import pyftpdlib' 2>/dev/null; then echo FTPBIN={base}/.venv/bin/python; "
        "else python3 -m venv {base}/.venv >/dev/null 2>&1 && "
        "{base}/.venv/bin/pip install --quiet pyftpdlib >/dev/null 2>&1 && "
        "{base}/.venv/bin/python -c 'import pyftpdlib' 2>/dev/null && echo FTPBIN={base}/.venv/bin/python; fi; true".replace("{base}", r.base))
    ftpbin = ""
    for line in probe.splitlines():
        if line.startswith("FTPBIN="):
            ftpbin = line[len("FTPBIN="):].strip()
    ftp_ready = bool(ftpbin)
    print("pyftpdlib:", f"OK ({ftpbin})" if ftp_ready else "MISSING (ftp server will be skipped)")

    print("== 4/5 generate deterministic test files ==")
    sizes = " ".join(f"--size {s}" for s in a.size)
    out = r.run(f"python3 {r.base}/servers/gen_files.py --root {r.base}/files {'--force' if a.force_restart else ''} {sizes}".strip())
    print(out.strip())

    print("== 5/5 start servers ==")
    start_servers(r, with_ftp=ftp_ready, restart=a.force_restart, ftpbin=ftpbin or "python3")
    show_status(r)

    userpart = f"{a.user}@" if a.user else ""
    print("\nDeployed. Manual verification: scripts/testenv/README.md")
    print(f"  ssh {userpart}{a.host} 'ls -l {r.base}/files | head'")
    print(f"  curl -s http://{a.host}:{HTTP_PORT}/manifest.json | python3 -m json.tool | head")


def cmd_smoke(a):
    r = remote_of(a)
    manifest = json.loads(r.run(f"cat {r.base}/files/manifest.json"))

    client = a.client and os.path.expanduser(a.client)
    if not client:
        client = os.path.join(tempfile.gettempdir(), "transfer_smoke_client")
        print(f"[smoke] building local client -> {client}")
        subprocess.run(["go", "build", "-o", client, os.path.abspath(os.path.join(HERE, ".."))], check=True)

    by_size = {}
    for e in manifest["files"]:
        by_size.setdefault(e["size"], e)
    picks = ([max(manifest["files"], key=lambda e: e["size"])] if a.perf
             else sorted(by_size.values(), key=lambda e: e["size"])[:a.count])

    userpart = f"{a.user}@" if a.user else ""
    uris = {
        "sftp": lambda rel: f"sftp://{userpart}{a.host}{r.base}/files/{rel}",
        "ftp":  lambda rel: f"ftp://{FTP_USER}:{FTP_PASS}@{a.host}:{FTP_PORT}/{rel}",
        "http": lambda rel: f"http://{a.host}:{HTTP_PORT}/{rel}",
    }

    tmp = tempfile.mkdtemp(prefix="transfer_smoke_")
    rows, failures = [], 0
    for proto, mk in uris.items():
        for e in picks:
            dst_dir = os.path.join(tmp, proto)
            os.makedirs(dst_dir, exist_ok=True)
            t0 = time.time()
            p = subprocess.run([client, "-i", mk(e["rel"]), "-o", dst_dir], capture_output=True, text=True)
            dt = max(time.time() - t0, 1e-6)

            ok_data = False
            got = os.path.join(dst_dir, e["rel"])
            if p.returncode == 0 and os.path.exists(got):
                with open(got, "rb") as f:
                    ok_data = hashlib.md5(f.read()).hexdigest() == e["md5"]
            passed = p.returncode == 0 and ok_data
            failures += not passed
            rows.append((proto, e["rel"], e["size"], round(dt, 2), round(e["size"] / dt / 1e6, 2),
                         "PASS" if passed else "FAIL"))
            if not passed:
                print((p.stdout or "")[-400:], (p.stderr or "")[-800:])

    print(f"\n{'protocol':<7} {'file':<22} {'bytes':>11} {'sec':>8} {'MB/s':>9}  result")
    for row in rows:
        print(f"{row[0]:<7} {row[1]:<22} {row[2]:>11} {row[3]:>8} {row[4]:>9}  {row[5]}")
    verdict = "ALL PASS" if failures == 0 else f"{failures} FAILURE(S)"
    print(f"\nsmoke verdict: {verdict}")
    print(f"(downloaded artifacts kept under {tmp} for manual inspection)")
    return 1 if failures else 0


def cmd_clean(a):
    stop_servers(remote_of(a))
    if not a.purge:
        return
    r = remote_of(a)
    # 双重防线：路径非根 + --yes显式确认，远端再兜底一次目录校验
    if not a.yes and input(f"type 'yes' to delete {r.base}: ").strip() != "yes":
        print("aborted"); return
    guard = (f"[ '{r.base}' != '/' ] && [ -d '{r.base}' ] && rm -rf '{r.base}' && echo purged || echo refused")
    print(r.run(guard).strip())


# --------------------------------------------------------------------------- CLI

def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("command", nargs="?", default="deploy",
                    choices=["deploy", "start", "stop", "status", "smoke", "clean"])
    ap.add_argument("--host", default=DEFAULT_HOST)
    ap.add_argument("--user", default=DEFAULT_USER, help="ssh user; empty => rely on ~/.ssh/config")
    ap.add_argument("--key", default=None, help="identity file for ssh/scp")
    ap.add_argument("--port", type=int, default=None, help="ssh port if not 22/none-configured")
    ap.add_argument("--base", default=DEFAULT_BASE, help="remote base directory (everything stays inside)")
    ap.add_argument("--size", action="append", default=[], help="extra file sizes, e.g. --size 64M (repeatable)")
    ap.add_argument("--client", default=None, help="local transfer binary for smoke (default: fresh repo build)")
    ap.add_argument("--force-restart", action="store_true", help="deploy: regenerate files & restart servers")
    ap.add_argument("--purge", action="store_true", help="clean: also delete the remote base dir")
    ap.add_argument("--yes", action="store_true")
    sp = ap.add_argument_group("smoke options")
    sp.add_argument("--count", type=int, default=3, help="size classes to pull per protocol (default 3)")
    sp.add_argument("--perf", action="store_true", help="pull only the largest file (throughput baseline)")
    a = ap.parse_args()

    if sys.version_info < (3, 8):
        print("python >= 3.8 required on the control machine", file=sys.stderr)
        return 2

    try:
        if a.command == "deploy":
            cmd_deploy(a)
        elif a.command == "start":
            start_servers(remote_of(a)); show_status(remote_of(a))
        elif a.command == "stop":
            stop_servers(remote_of(a))
        elif a.command == "status":
            show_status(remote_of(a))
        elif a.command == "smoke":
            return cmd_smoke(a) or 0
        elif a.command == "clean":
            cmd_clean(a)
    except RuntimeError as e:
        print(f"ERROR: {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
