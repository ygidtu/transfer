# transfer

[![CI](https://github.com/ygidtu/transfer/actions/workflows/ci.yml/badge.svg)](https://github.com/ygidtu/transfer/actions/workflows/ci.yml)

English | [简体中文](README.zh-CN.md)

Reliable file transfers between machines over **SFTP/SCP, FTP, HTTP(S) and S3** — one binary, one command line, with verified resume after interruptions.

```bash
transfer -i report.pdf          ssh://workbox/data/reports        # push to a server (host from config)
transfer -i sftp://workbox/dump ./backups                         # pull from a server (same alias works both ways)
transfer -i release.iso         https://mirror.example.com/pub/big -o downloads/   # fetch any static HTTP source
transfer -i logs/               "s3://staging/backups"            # upload to S3-compatible storage
```

Every command above is runnable as-is once [credentials](#credentials-and-proxies) are set up — no passwords ever appear on the command line. (`backup` in later examples refers to an FTP-style host block; use an alias whose block matches the protocol you're using.)

## Why transfer

Ordinary copy commands fail in the ways that matter for real transfers: a dropped SSH connection at 95% restarts the whole file; passwords end up percent-encoded in URIs and visible in `ps`; every protocol has its own tool with its own flags. transfer addresses all three:

- **One syntax for many protocols.** `-i`/`-o` accept local paths or remote URIs, so push, pull and local copy share the same command shape ([URI formats](#uri-formats)).
- **Verified resume, not optimistic append.** An interrupted file resumes only after both sides' first bytes verify equal; a stale or foreign target is detected and rewritten instead of corrupted. A per-run state ledger lets repeat runs skip completed files without reading them at all.
- **Self-healing transfers.** sftp downloads reconnect and continue from the consumed offset when the network drops mid-stream ([details](#failure-behavior--limitations)).
- **Secrets stay out of argv.** An ssh/config-style configuration file with `${VAR}` expansion keeps passwords off the command line, out of logs and away from the process list ([details](#credentials-and-proxies)).
- **Operational by default.** Parallel workers (`-n`), daily daemon mode (`-d`), `--debug` decision logging, and cross-platform builds (Linux/macOS/Windows × amd64/arm64) with version stamping baked into every binary.

## Installation

**Pre-built binaries**: download the one matching your platform from the [releases page](https://github.com/ygidtu/transfer/releases). Every build reports its exact source:

```console
$ transfer --version
Current version : ...
Git Commit Hash : ...
UTC Build Time  : ...
Golang Version  : ...
```

**From source** (requires a Go toolchain per [`go.mod`](go.mod)):

```bash
git clone git@github.com:ygidtu/transfer.git
cd transfer
go build -o transfer .
./transfer --help
```

`build.py` (python3 only) wraps the cross-compilation matrix used for releases: `./build.py` builds natively, `-p linux -a arm64` targets a specific platform, and `--all` produces every supported target with version info stamped via ldflags. Module downloads can be routed through any GOPROXY mirror if needed.

## Concepts: URIs and endpoints

Each side of a transfer (`-i` source, `-o` target) is either a **local path** or a **remote URI**. Positional form is also accepted — `transfer <source> [<target>]`, first positional = source, last = target; anything between them is ignored, so pass exactly two.

Remote→remote transfers relay through the machine running transfer by design (data flows through its memory/disk); S3 endpoints pair with local only and this is enforced at runtime with an explicit error otherwise.

### URI formats

| Scheme | Syntax | Defaults & notes |
|--------|--------|------------------|
| *(local)* | `./relative/path` or `C:\Windows\path` | bare paths are converted to file URIs automatically, per platform rules |
| `ssh`, `sftp` | `ssh://[user[:password]@]host[:port]/remote/path` | port 22; auth via [credentials](#config-file-sshconfig-style) or keys — prefer those over inline passwords; `sftp://` is an alias of `ssh://`; when nothing supplies a user at all, the OS account name is used as fallback |
| `ftp` | `ftp://[user[:password]@]host[:port]/dir` | port 21; works with both LIST- and MLSD-style servers |
| `http`, `https` | `https://host[:port]/path` | read-only: any static server works for single files; directory listings require the paired transfer-server protocol (see [examples](#paired-http-server-mode)) |
| `s3` | `s3://profile[/key-prefix]` | `profile` selects an AWS profile — see [S3 setup](#s3--minio-compatible-storage) for the exact file layout this expects; bare `s3` without `://` is a local path, not a scheme |

## Credentials and proxies

Read this section before the examples: it defines the host aliases (`workbox`, `backup`, …) that every example command then uses. URIs may carry `user:password` inline — that still works everywhere for backward compatibility, but special characters must be percent-encoded (`@ : / # ?`) and secrets become visible via the process list. The config file removes both problems; after setup, URIs only describe *where*.

### Config file (ssh/config style)

The tool looks for a credentials config in this order — **first existing file wins**, and it only ever reads the file, never creates or writes one anywhere:

1. `--config/-c <path>` — explicit path; must exist, typos are fatal rather than ignored
2. `$TRANSFER_CONFIG` environment variable (`~` expanded)
3. `./transfer.conf` in the working directory (handy for per-project overrides)
4. OS config dir: macOS `~/Library/Application Support/transfer/config`, Linux `~/.config/transfer/config`, Windows `%AppData%\transfer\config`
5. OpenSSH's own `~/.ssh/config` — **last-resort fallback only**, parsed in a tolerant mode described below

The last entry means an alias that already exists for ssh keeps working here with zero duplication: after nothing else matched, `sftp://ss/...` resolves `ss` through your existing OpenSSH configuration. Because that file is written for OpenSSH rather than this tool, it alone gets lenient treatment — unknown directives are skipped (logged under `--debug`) instead of failing the run; `Host`, `HostName`, `User`, `Port` and `IdentityFile` map as usual, and a single-hop `ProxyJump <host>[:port]` becomes the equivalent per-host `Proxy ssh://<host>` entry. Multi-hop ProxyJump chains are reported and ignored (no leg is guessed), and parsing stops at the first `Match` line so conditional sections can never leak settings onto other hosts. Your dedicated transfer files keep strict semantics: an unknown directive there remains a fatal typo check.

Create it once, e.g.:

```bash
mkdir -p ~/.config/transfer && ${EDITOR:-vi} ~/.config/transfer/config
```

Format — ssh/config blocks; a full-line comment starts with `#`, and `" #"` (space before hash) starts an inline comment so passwords containing `#` stay safe:

```ssh-config
Host backup bastion-1               # one block may serve several alias tokens
    HostName   192.0.2.10           # real address behind the aliases (see matching rules)
    Port       21                   # used only when the URI omits a port
    User       ftpuser
    Password   ${FTP_PW}            # ${VAR} / ${VAR:-fallback}, expanded from shell env

Host workbox                        # ← the alias every example below uses
    HostName   w.example.com
    User       deploy
    IdentityFile ~/.ssh/id_work     # per-host key for ssh/sftp (~ supported)
    # Proxy      ssh://jump.example.com    # optional: route this host through a jump proxy (see Proxies)
```

### Minimal end-to-end example

Three artifacts, same screen, one host token — this is the whole workflow:

```ssh-config
# 1) ~/.config/transfer/config (or ./transfer.conf; discovery order above)
Host workbox
    User     deploy
    Password ${WORKBOX_PW}          # value comes from the environment, never lives here
```

```bash
# 2) export the secret in your shell (loaded by any rc file / secret manager you like)
export WORKBOX_PW='…'
```

```bash
# 3) run transfer — no password anywhere on the command line; "workbox" matches the block above
transfer -i report.pdf -o sftp://workbox/data/reports/
```

### Named endpoints (one-line transfers across protocols)

A Host block can describe a complete endpoint — protocol plus default path — so both sides of a transfer can be referenced by name:

```ssh-config
Host lab
    Protocol     ssh             # ssh|sftp|ftp|http|https|s3|file (default ssh)
    HostName     lab.example.org
    User         deploy
    IdentityFile ~/.ssh/id_lab
    BasePath     /data/dumps     # this endpoint's default landing path

Host store
    Protocol     ftp
    HostName     files.example.net
    Port         2121
    User         svc
    Password     ${STORE_PW}
    BasePath     /srv/uploads
```

```bash
transfer -i lab -o store                 # /data/dumps  →  /srv/uploads
transfer -i lab:/run21 -o store:/2026    # appended to BasePath: /data/dumps/run21 → /srv/uploads/2026
transfer -i lab -o ./local-backup        # named endpoints mix freely with plain local paths
```

Form rules — designed so a typo can never silently write to the wrong place:

- `alias:/abs/path` requires a configured alias; an unknown name is a hard error (never falls back to a local path).
- A bare `alias` resolves as an endpoint when a block matches, otherwise keeps its ordinary local-path meaning (full backward compatibility). Every resolution is announced: `endpoint "lab" resolved via config: ssh://lab.example.org:22/data/dumps`.
- Single-letter prefixes (`c:/...`) are always drive letters, never aliases.
- For `s3`, the block's `HostName` is the AWS profile name and `BasePath` the key prefix; credentials/keepalive/proxy directives apply to named endpoints exactly as they do to URIs.

### Host matching rules

Applied independently to the source, the target and any proxy endpoint:

- A `Host` token matches the **URI host as written** (so an alias like `sftp://workbox/…` matches before any address resolution); comparison is case-insensitive; **the first matching block wins**.
- Matching is exact per token — there are **no wildcard patterns**: ssh-style `Host *.example.com` / `Host *` blocks are not supported and will never match.
- Config values **fill gaps only** — anything explicit in the URI always takes precedence (full backward compatibility).
- If the URI host is not an IP literal and the block defines `HostName`, the address resolves to it, so `-o ssh://workbox/data` behaves like an ssh alias; IP literals are never rewritten.
- For `ssh://` endpoints with no user from any source, the current OS account name is used as last resort (that's why a bare `ssh://host/...` can sometimes "just work").

### `${VAR}` expansion

Values support `${NAME}` and `${NAME:-default}`, expanded **from shell environment variables only** — there is no include/source mechanism inside the config, and names must look like `[A-Za-z_][A-Za-z0-9_]*`. A referenced variable that is unset and has no default produces a log warning naming the variable (never its value) and yields an empty field — when debugging auth failures, run with `--debug` and look for lines such as `host workbox: password filled from config (value hidden)` to confirm a block was actually matched.

### Keepalive tuning (per-host, OpenSSH names)

ssh/sftp connections probe with `keepalive@openssh.com` every **15 s** by default and close a transport after **3 consecutive** probe failures — the dead connection then flows into the existing recovery paths (reads re-dial and resume; writes fail fast into the ledger). Tune per host with the OpenSSH directive names, honored in dedicated files and in `~/.ssh/config` alike:

```ssh-config
Host somebox
    ServerAliveInterval   30    # probe every 30 s; 0 disables probing entirely
    ServerAliveCountMax   5     # tear down after 5 consecutive failures
```

### Proxies

The proxy used for an endpoint is resolved, highest priority first:

1. `Proxy` directive of the matching config block — per-host, e.g. under `Host nat-files`: `Proxy socks5://127.0.0.1:1080`
2. `--proxy/-x <uri>` flag — applies to whichever endpoint this run talks to
3. `$TRANSFER_PROXY` environment variable — global fallback

Nothing configured → direct connections, exactly as before proxies existed. Whichever source supplies it, the jump/proxy endpoint itself receives the same credential completion: a bare `-x ssh://jump.example.com` can be fully credentialed from its own Host block or `TRANSFER_USERNAME/PASSWORD` without argv ever containing a secret. Malformed proxy URIs fail fast with an error that never echoes the URI text (it may embed a password).

Accepted schemes depend on the endpoint type — a proxy set for one type does **not** silently apply to another (`-x ssh://…` against an HTTP source is a configuration error, not a fallback to direct):

| Endpoint | Accepted proxy schemes | Behavior |
|----------|------------------------|----------|
| ssh / sftp | `ssh://`, `socks5://` | the jump host dials through a second SSH session; any other scheme is rejected explicitly |
| http(s) source/target, S3 | `http://`, `https://` (SOCKS where the runtime supports it) | applied via the standard HTTP transport |

### Environment variables

| Variable | Purpose |
|----------|---------|
| `TRANSFER_USERNAME` / `TRANSFER_PASSWORD` | global fallback credentials for endpoints left without any |
| `${VAR}` inside config values | per-host secret expansion from shell env (see above) |
| `TRANSFER_CONFIG` | override the config file location |
| `TRANSFER_PROXY` | global proxy fallback (lowest priority) |
| `TRANSFER_STATE_PATH` | override the state ledger location ([Resume & integrity](#resume--integrity)) |

Full precedence chains — credentials: **inline URI > matching config block > env fallback > OS user** (ssh only); proxies: **config-block Proxy > `-x` > `$TRANSFER_PROXY`**. Passwords are never logged at any stage. Default ssh key lookup is platform-aware (`~/.ssh/id_rsa`; `%USERPROFILE%\.ssh\id_rsa` on Windows).

## Command-line options

### Synopsis

```
transfer [options] [--input <src>] [--output <dst>]
transfer <source> [<target>]          # positional form (see Concepts)
```

### Options

| Option | Description |
|--------|-------------|
| `-i`, `--input <uri>` | source (required): local path or remote URI — [URI formats](#uri-formats) |
| `-o`, `--output <uri>` | target for transfers, same forms as input; required unless running in `--server` mode |
| `-n`, `--n-jobs <int>` | parallel workers per run (default 1; FTP caveat under [limitations](#known-limitations)) |
| `--skip` | skip hidden entries while enumerating directories |
| `--scp` | enable concurrent-read/write transfer mode on ssh sessions |
| `-c`, `--config <path>` | path to the credentials config file (overrides discovery order) |
| `-r`, `--rsa <path>` | private key for ssh auth; a matching config block's `IdentityFile` always takes precedence over this flag, and without either it defaults to `~/.ssh/id_rsa` |
| `-x`, `--proxy <uri>` | proxy for this run — scheme support depends on the endpoint type ([Proxies](#proxies)) |
| `-b`, `--bucket <name>` | S3 bucket override (default: first bucket of the profile) |
| `-s`, `--server <url>` | serve a directory over transfer's paired HTTP protocol instead of transferring; no output side is involved or required |
| `-d`, `--daemon` | run once daily at 12:30 local time (a missed slot runs at the next day's), then idle on schedule |
| `--debug` | per-file decision logging; all levels go to stdout — capture with `> run.log 2>&1` (the progress bar stays on the terminal) |
| `-v`, `--version` / `-h`, `--help` | build stamp / usage summary |

## Examples

All examples use the host aliases from [credentials](#config-file-sshconfig-style); swap in your own tokens or explicit URIs as needed. Placeholders below are documentation-only addresses (RFC-reserved ranges and `.example.com`).

### Local copy

```bash
transfer -i project/ -o backup/project-2026      # recursive copy, hidden files included
transfer --skip -i project/ -o backup/clean      # ...without dotfiles/dot-directories
```

### SSH / SFTP (via config aliases)

```bash
transfer -i report.pdf  -o ssh://workbox/data/reports        # push one file (user+key from the block)
transfer -i sftp://workbox/dump -o ./backups                 # pull a whole directory tree
transfer -r ~/.ssh/id_work -i build.tar -o ssh://workbox/incoming   # explicit key — but note IdentityFile in config wins if both set
```

### FTP

Use the default `-n 1` while an FTP endpoint is involved ([why](#known-limitations)). Credentials via a `ftp` Host block keep passwords off argv:

```bash
transfer -i export.csv      -o ftp://backup/uploads/         # push (block supplies user/password/port)
transfer -o ./downloads/    -i ftp://backup/reports          # pull
```

Legacy inline form, supported for backward compatibility only — avoid where possible since it percent-encodes special characters and leaks into the process list: `ftp://user:pass@example.com:21/path`.

### Paired HTTP server mode

One machine serves a directory over transfer's own protocol; another pulls from it. The serving side needs no output path (`--server` is exempt from `-o`). Any third-party static HTTP server also works as a **read-only** single-file source with the same fetch syntax:

```bash
transfer --server http://0.0.0.0:8080 -i /srv/share              # on the serving machine
transfer -i http://w.example.com:8080/file.bin -o ./downloads/   # on the fetching machine
transfer -i https://mirror.example.com/pub/big.iso -o ./out/     # plain static server, single file only
```

### S3 / MinIO-compatible storage

Layout this tool expects (verified against aws-sdk-go-v2 behavior): named profiles live under `[profile <name>]` sections in `~/.aws/config`, and **the credentials file must contain a section with the same bare name** — without it, transfer aborts with "do no have profile" before any request. `region` is required by the SDK; this tool additionally honours `endpoint_url` from the credentials section for custom backends:

```ini
; ~/.aws/config — profile settings (SDK v2 naming convention!)
[default]
region = ap-east-1

[profile staging]           ; ← "profile " prefix is mandatory for named profiles here
region = ap-east-1

; ~/.aws/credentials — same bare name must exist; keys (+ optional endpoint_url) live here
[staging]
aws_access_key_id     = ...
aws_secret_access_key = ...
endpoint_url          = http://minio.example.net:9000   ; read from this file by design
```

```bash
transfer -i dist/  -o "s3://"                               # default profile, first bucket, bucket root
transfer -i dist/  -o s3://staging/builds                   # named profile under a key prefix
transfer -i s3://prod/snapshots --bucket nightly -o ./out   # explicit pull with bucket override
```

### Jump host / SOCKS proxy

Prefer the per-host `Proxy` directive (see [Proxies](#proxies)); the flag form applies one proxy to the current run:

```bash
transfer -x ssh://jump.example.com  -i sftp://192.0.2.30/dump -o ./out    # jump through a second SSH host
transfer -i payload.tar.gz -x socks5://127.0.0.1:1080 -o ftp://198.51.100.7/uploads   # ...or via a local SOCKS entry
```

### Nightly daemon runs

```bash
transfer -d -i sftp://workbox/dumps/ -o /var/backups  # executes daily at 12:30; a missed slot rolls to the next day
```

## Resume & integrity

- Every file is compared before writing: matching target → skipped; otherwise rewritten **or resumed**. Resume requires live verification that the target really is a prefix of the source (first 8 KiB read from both sides) — an unverified or foreign target can never be appended to.
- Completed files are recorded in a JSON ledger beside the local side of the transfer: `<target dir>` on downloads, `<source dir>` on uploads; never in `$HOME`. Repeat runs skip records whose source signature (size + mtime) still matches — with zero reads. `TRANSFER_STATE_PATH` relocates it.
- The ledger deletes itself after a fully successful run and survives interrupted or failed ones — exactly when the next attempt benefits from it. Without any ledger, plain size-based resume still works.
- `state.json` is a reserved name: it is never enumerated as data, so stale ledgers in synced folders are not transferred.

## Failure behavior & limitations

sftp downloads self-heal across network drops: reconnect with exponential backoff, seek to the consumed offset and continue; progress never rewinds; keepalive probes every 15 s prevent idle disconnects. SSH's per-packet integrity turns wire errors into hard errors rather than silent corruption. Uploads fail fast on transport death — rerun the command and resume/verification take it from there. A run in which any file failed keeps its ledger for the next attempt; a clean run removes it.

### Known limitations

- The process exits 0 even when individual files fail (failures are logged as warnings). Until exit-code aggregation lands, drive automation from logs/ledger presence rather than exit status alone.
- Files ≥10 MiB are checksummed by head+tail chunks; corruption strictly in the middle is not detected. Chunk-level digests are planned on top of the ledger schema (versioned for this).
- A silently half-open TCP connection (peer vanishes without RST) is now detected by the keepalive probe and the transport torn down (default ~45 s: 15 s × 3 failures; tunable per host, see [keepalive tuning](#keepalive-tuning-per-host-openssh-names)). What remains on the roadmap is per-request deadlines inside the sftp layer, which would bound every individual operation rather than relying on probe cadence.
- FTP shares one control connection across workers — use `-n 1` with FTP endpoints; local/sftp/http scale freely.
- Concurrent processes sharing a ledger do not merge (last writer wins). Give each task its own directory, or set `TRANSFER_STATE_PATH` per process.

## Development & CI

```bash
go build ./... && go vet ./...       # compile + static checks (CI enforces both)
go test -race ./...                  # full unit suite, race-enabled
./scripts/deploy_transfer_env.py     # optional: provisions a local FTP/HTTP/SFTP test environment
                                     # (target via TRANSFER_TEST_* env vars; smoke matrix with md5 verification)
```

CI runs gofmt/vet/build and `go test -race` on ubuntu/macos, plus the five-target cross-compilation matrix for every push. See [CHANGELOG.md](CHANGELOG.md) for release history.
