# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Release discipline: version numbers are bumped by the maintainer at release time only — never
mid-session. Ad-hoc builds carry the git hash, not a version number.

## [0.2.3] - 2026-12-21

Current release, on top of the 0.2.2 line.

### Added

- **Per-host keepalive tuning with enforcement**: `ServerAliveInterval` / `ServerAliveCountMax`
  directives (OpenSSH names, honored in dedicated config files and in the `~/.ssh/config`
  fallback alike). Defaults keep the proven stance — probe every 15 s, tear down after 3
  consecutive failures — and `Interval 0` disables probing per host. The teardown is the point:
  a dead transport is now closed at the network layer (~45 s worst case instead of waiting on
  OS retransmission timeouts), feeding dead connections straight into the existing read-side
  re-dial or write-side fail-fast + ledger paths. Keepalive logic extracted behind a minimal
  interface so the failure/teardown/reset semantics are unit-locked.
- **Named endpoints — the config file becomes a multi-protocol endpoint registry**: a Host block
  can now carry `Protocol` (ssh|sftp|ftp|http|https|s3|file) and `BasePath`, enabling
  `transfer -i lab -o store`, `transfer -i lab:/run21 -o store:/2026`, and mixing named endpoints
  with plain local paths. Safety rules are first-class: the `alias:/path` form hard-errors on
  unknown aliases (a typo can never silently write to a local path), bare tokens keep full
  backward compatibility by falling back to local-path meaning when unmatched, every resolution
  is announced in the log, single-letter prefixes are always drive letters, and s3 aliases map
  HostName→profile with BasePath as the key prefix. All credential/keepalive/proxy directives
  apply to named endpoints exactly as to URIs. Full-chain E2E (config alias → in-process
  SSH/SFTP server → real transfer with byte verification) added; suite at 57 cases.

## [0.2.2] - 2026-12-15

The 0.2.2 line. Contains everything below; binaries stamped with this version match the
git tree they were built from (see `--version` output for the git hash).

### Added

- **Resume state ledger** (`state.json`): per-file completion records keyed by source signature
  (size + mtime) and target size, enabling zero-read skipping on repeat runs. Placed beside the
  local side of each transfer — download: `<target dir>`, upload: `<source dir>`; never in `$HOME`.
  Versioned schema with atomic tmp+rename persistence; corrupt or unreadable state degrades to
  fresh-ledger behavior instead of failing transfers. The ledger is deleted automatically after a
  fully successful run and survives interrupted/failed runs for the next attempt. `state.json` is
  a reserved filename excluded from directory listings so stale ledgers are never synced as data.
  Override location with `TRANSFER_STATE_PATH`.
- **Credential indirection (ssh/config style)**: per-host username/password/port/identity from a
  config file (`--config`/`-c`, `$TRANSFER_CONFIG`, `./transfer.conf`, OS config dir) or the global
  `TRANSFER_USERNAME`/`TRANSFER_PASSWORD` fallback. `${VAR}` / `${VAR:-default}` expansion keeps
  secrets out of argv, process lists and percent-encoded URIs; passwords are never logged. Non-IP
  host tokens resolve through `HostName` like ssh aliases. URI-inline credentials always win, so
  existing usage is unaffected. See README §3.
- **Proxy / jump-host support, configurable per endpoint**: a `Proxy <uri>` directive inside any
  Host block of the credentials config (resolved highest priority), then `-x/--proxy`, then the new
  `$TRANSFER_PROXY` global fallback; nothing configured means direct connections exactly as before.
  Proxy endpoints themselves go through the same credential completion, so a bare jump URI can be
  fully credentialed from config/env. Accepted schemes are endpoint-dependent (ssh/sftp: `ssh://`
  or `socks5://`; http/S3: http(s) proxies) and mismatches fail loudly instead of silently going
  direct. Malformed proxy URIs error without ever echoing the URI text. See README → Proxies.
- **Chinese documentation**: full translation (`README.zh-CN.md`) with a language switcher in both
  files; the English README was restructured around concepts → credentials/proxies → options →
  password-free example gallery built on config aliases, and every command/example is verified to
  be runnable against the documented configuration.
- **In-process E2E test harness for proxy paths** (and HTTP status semantics): a minimal SOCKS5
  relay stub plus an in-memory SSH+SFTP server let the socks5 branch, jump-host wiring, unreachable-
  proxy fail-fast and http transport-proxy assembly run as repeatable unit tests on any machine —
  no external hosts required.
- **sftp resilience**:
  - read streams auto-reconnect and resume from the consumed offset on network drops (exponential
    backoff, bounded give-up) — flaky-network downloads survive without manual re-runs and
    progress never rewinds;
  - session-level re-dial when the whole SSH transport dies mid-transfer (serialized across
    workers with an in-lock liveness probe), healing even hard disconnects transparently;
  - OpenSSH-style keepalive probes every 15 s against NAT/firewall idle drops, bound to their own
    connection instance at spawn so stale instances exit within one interval instead of drifting.
- **OpenSSH `~/.ssh/config` compatibility (last-resort discovery)**: when nothing higher in the
  chain matches, host aliases resolve through your existing OpenSSH configuration — so an alias that
  already works for ssh (`sftp://ss/...`) works here with zero duplication. Because that file is
  written for OpenSSH, it alone gets a tolerant parse mode (unknown directives skipped under
  `--debug` instead of failing the run): Host/HostName/User/Port/IdentityFile map as usual and a
  single-hop `ProxyJump <host>[:port]` becomes the equivalent per-host `ssh://` Proxy entry;
  multi-hop chains are reported and ignored rather than guessed, parsing stops at the first `Match`
  so conditional sections can never leak onto other hosts, and dedicated transfer files keep their
  strict fatal-on-typo semantics untouched.
- **Multi-protocol test environment deployer** (`scripts/`, playbook: `scripts/testenv/README.md`):
  one command provisions FTP (isolated venv), static HTTP and SFTP servers on a remote box with
  deterministic seeded fixtures plus an md5 manifest, then runs an md5-verified three-protocol
  smoke matrix with throughput reporting. This harness found several production bugs pre-release.
- **CI pipeline** (GitHub Actions): gofmt + vet + build + `go test -race` on ubuntu/macos, plus a
  five-target cross-compilation matrix.

### Changed

- All file copies use a shared 512 KiB buffer: fewer syscalls everywhere; for pkg/sftp it enables
  RTT-overlapping READ fan-out where the peer benefits. Measured neutral (within noise) on the
  capped test link (~1 MB/s hard cap, proven independently via raw ssh and parallel probes); kept
  as a correctness-preserving default, not claimed as a throughput win there.
- Resume decisions are explicit and unit-tested: an unverified target can never be appended to —
  resumption requires live first-bytes verification between source and destination; pre-existing
  partial files still resume once their heads verify against the source.
- Unparseable URIs now explain percent-encoding requirements and point at the config/env
  indirection instead of failing cryptically on special characters.
- Daemon scheduling reimplemented on the standard library (replaces an abandoned third-party
  fork); schedule semantics unchanged.

### Fixed

Data-integrity, crash and protocol bugs:

- **Repository did not compile on `main`** (`File.Name()` lost in an old merge); restored, with CI
  now guarding this class of regression.
- **>10 MB head+tail MD5 tails were never read** (s3/ftp): checksums became head+zeros so
  validation could never match and every run re-transferred large files. All backends switched to
  `io.ReadFull` probes; short-read flakiness eliminated.
- **Same-size mismatch corruption**: equal sizes with different content used to append the source
  after the target, doubling it. Now rewritten from scratch; combined with head verification, an
  unverified or foreign target can never be appended to (caught live before release).
- **sftp directory-listing panic** (`listFiles`): any non-notexist error of `Stat` — permission,
  timeout or a transport blip mid-listing — dereferenced a nil FileInfo and crashed the process;
  walk steps with errors were processed instead of skipped. Both paths now return/continue safely.
- **Nil-pointer panic pushing to not-yet-existing sftp targets.**
- **HTTP client mode could not talk to third-party static servers**: it stat()ed remote paths
  locally, derived its "root" from the whole URI path and shredded filenames with cutset-based
  TrimLeft until Path became empty, and required a proprietary `/list` endpoint (it parsed the HTML
  404 as JSON). Now: credential-free base-URL semantics plus HEAD-probe single-file fallback;
  paired transfer-server mode unchanged. Response-body leaks in `exists`/`mkdir`/`/list` closed.
- **FTP single-file sources reported "not exist"** on MLSD-style servers: replaced by a three-tier
  stat probe (SIZE command → parent-dir LIST match → direct LIST), fixing resume-offset metadata
  along the way.
- **Path mapping corrupted relative single-file names** (`GetTarget` used Replace with "." source
  dirs, eating the first dot of filenames); prefix semantics now. `sftp://` registered as an alias
  of `ssh://`. Local directory walk with `--skip` no longer dereferences nil FileInfo on stat
  failures; local large-file MD5 fd leak closed.
- **Windows local paths broke URI parsing fatally** (`file://C:\...`): per-platform correct file
  URIs now, POSIX output byte-identical to before (regression-tested).
- **Hidden double download eliminated**: transfers to absent targets skip both-side checksum probes;
  measured ~2.8× faster first pull of sub-10 MiB files on a bandwidth-capped link.
- **`--proxy/-x` never actually took effect for sftp**: `NewSftp` accepted the proxy argument but
  silently dropped it into nothing (field always nil), so every connection dialed direct — found by
  live debugging, fixed with a relay-carried E2E test that fails if the wiring regresses. Same pass
  removed the double handshake both ssh and ftp performed (constructors connected *and* callers
  re-connected; ftp also leaked one ServerConn per extra connect), and bound keepalive instances to
  their own connection so reconnects no longer orphan immortal goroutines.
- **Default ssh key lookup was Windows-broken**: it built the path from `os.Getenv("HOME")`, which
  does not exist there — yielding a relative `.ssh/id_rsa` that silently disabled public-key auth.
  Now resolved through the platform-aware home (`%USERPROFILE%\.ssh\id_rsa` on Windows), regression-
  tested cross-platform. While fixing: ssh username defaulting moved *after* config/env completion
  (the eager OS-user fallback inside `CreateProxy` had made a Host block's `User` and
  `TRANSFER_USERNAME` permanently ineffective for ssh endpoints), and undefined `${VAR}` in
  password/port/identityfile now warns by name instead of silently emptying the field.
- **CLI gate swallowed nothing but also demanded nothing sensible**: `--server` mode required an `-o`
  target it never uses (fatal before its own branch ran); the exemption is real now, enforced at both
  CLI and library level with tests — plus the server-mode startup path no longer swallows client-
  creation errors.
- **Systematic review sweep of every backend** (all crash-class items fixed, each regression-tested):
  local directory walk dereferenced nil FileInfo on stat failures whenever `--skip` was set; HTTP
  responses were never status-checked (a missing file "existed", error pages became checksums) —
  now ≥400 is a hard error while the third-party `/list` fallback path stays intact by design test;
  sftp SCP mode leaked one SSH session per connect by building two clients and discarding the first;
  aws `write()` reported success when its parent-directory step failed, four `log.Fatalf` sites in
  connection setup bypassed unified error handling (all now returned), and a misuse guard inside a
  worker no longer kills the whole process for one bad file pair.

### Verified

- Old-vs-new parity matrix across scenarios with byte-identical outputs during the buffered-copy
  and probe-skip changes.
- Controlled benchmarking: absent-target probe skip ≈2.8× faster first pulls; buffered copies neutral
  within noise; hard ~1 MB/s path cap established independently — recorded so future optimization
  targets real bottlenecks only.
- Stability suite: consecutive sftp pulls with zero failures across a full day including degraded
  link windows (degradation manifests as slowdown, never failure or corruption); fault-injection
  unit tests for mid-stream transport death healing at exact offsets and bounded give-up on
  persistent outage. A live wire-pull drill in production is pending (test box runs internal-sftp).
- Three-protocol smoke against the deployed test environment: ALL PASS with md5 verification.
