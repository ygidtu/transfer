# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Release discipline: version numbers are bumped by the maintainer at release time only — never
mid-session. Ad-hoc builds carry the git hash, not a version number.

## [0.2.2] - 2026-12-15

Current release. Contains everything below; binaries stamped with this version must match the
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
- **sftp resilience**:
  - read streams auto-reconnect and resume from the consumed offset on network drops (exponential
    backoff, bounded give-up) — flaky-network downloads survive without manual re-runs and
    progress never rewinds;
  - session-level re-dial when the whole SSH transport dies mid-transfer (serialized across
    workers with an in-lock liveness probe), healing even hard disconnects transparently;
  - OpenSSH-style keepalive probes every 15 s against NAT/firewall idle drops.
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
