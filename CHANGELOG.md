# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Release discipline: version numbers are bumped **once, at release time** (build.py stamp +
CHANGELOG entry + git tag), and only by the maintainer's decision — never mid-session.
Deployed binaries must match a released version; ad-hoc builds carry the git hash only.

**Version retraction (2026-12-15):** stamps 0.2.3, 0.2.4 and any announced bump beyond them were
created in error during one work session without ever being tagged or deployed; they are withdrawn
and must not be referenced or trusted. **The highest released version is v0.2.2** (deployed to the
test host on 2026-12-15). Everything listed under [Unreleased] below accumulates on top of it and
takes its next number only when a release is cut.

## [Unreleased]

All items below are built, tested and pushed but **not part of any released version yet** — they
sit on top of v0.2.2 and will ship together with the next maintainer-cut version number.

### Added

- **Resume state ledger** (`state.json`): per-file `done` records keyed by source signature
  (size + mtime) and target size enable zero-read skipping on repeat runs. Placed beside the local
  side of each transfer — download: `<target dir>`, upload: `<source dir>`; never in `$HOME`.
  Versioned schema, atomic tmp+rename writes; corrupt/unreadable state degrades to fresh-ledger
  behavior instead of failing transfers. Auto-deleted after a fully successful run; survives
  interrupted/failed runs for the next attempt. `state.json` is a reserved filename excluded from
  listings. Override location with `TRANSFER_STATE_PATH`. *(Note: the ledger itself shipped in the
  v0.2.2 test deployment; this entry covers its hardened lifecycle — placement rules, prefix-verified
  resume without trusting records, auto-cleanup.)*
- **Credential indirection (ssh/config style)**: per-host user/password/port/identity from a config
  file (`--config`/`-c`, `$TRANSFER_CONFIG`, `./transfer.conf`, OS config dir) or the global
  `TRANSFER_USERNAME`/`TRANSFER_PASSWORD` fallback; `${VAR}` / `${VAR:-default}` expansion keeps
  secrets out of argv and percent-encoding pain. Non-IP host tokens resolve via `HostName` like ssh
  aliases. URI-inline credentials always win (backward compatible). See README §3. *(Core shipped
  in v0.2.2; entry extended here for IdentityFile precedence and error guidance.)*
- **sftp session-level self-heal**: when the whole SSH transport dies mid-transfer — the dominant
  failure mode on flaky links, which file-level reopen alone cannot recover — `retryReader` triggers
  a full ssh+sftp re-dial (serialized across workers with an in-lock liveness probe) and resumes
  transparently from the consumed offset; bounded give-up preserves failure accounting for the
  ledger's next-run verified resume.
- **Multi-protocol test environment deployer** (`scripts/`, playbook: `scripts/testenv/README.md`):
  one command provisions FTP (isolated venv), static HTTP and SFTP servers on a remote box with
  deterministic seeded fixtures + md5 manifest, then runs an md5-verified three-protocol smoke
  matrix with throughput reporting. This harness found several production bugs before release.
- **CI pipeline** (GitHub Actions): gofmt + vet + build + `go test -race` on ubuntu/macos plus a
  five-target cross-compilation matrix.

### Changed

- All file copies use a shared 512 KiB buffer (`copyBuffered`): fewer syscalls; for pkg/sftp it
  enables RTT-overlapping READ fan-out where the peer benefits. Measured neutral (within noise) on
  the capped test link (~1 MB/s hard cap proven by raw-ssh and 3-way parallel probes); kept as a
  correctness-preserving default, **not** claimed as a throughput win there.
- Resume decisions are explicit and tested (`decideWrite` + live first-bytes verification): an
  unverified target can never be appended to; pre-ledger partial files still resume once their
  heads verify against the source.
- Unparseable URIs now explain percent-encoding and point at the config/env indirection.

### Fixed

Post-v0.2.2 defects (first three reproduced in production use):

- **sftp directory-listing panic** (`listFiles`): any non-notexist error of `Stat` — permission,
  timeout or a transport blip mid-listing — dereferenced a nil FileInfo and crashed the process;
  walk steps with errors were also processed instead of skipped. Both paths now return/continue
  safely. **This is very likely the panic reported from field use of v0.2.2.**
- **HTTP client mode could not talk to third-party static servers**: it stat()ed remote paths
  locally, derived its "root" from the whole URI path and shredded filenames with cutset-based
  TrimLeft until Path became empty, and required a proprietary `/list` endpoint (JSON parse of an
  HTML 404). Now credential-free base-URL semantics + HEAD-probe single-file fallback; paired
  transfer-server mode unchanged. Also closes the `/list`, `exists`, `mkdir` response-body leaks.
- **FTP single-file sources failed as "not exist"** on MLSD-style servers: three-tier stat probe
  (SIZE → parent-dir LIST match → direct LIST) replaces the single unreliable listing path, fixing
  resume-offset metadata along the way.
- **Path mapping corrupted relative single-file names** (`GetTarget` used Replace with "." source
  dirs, eating the first dot of filenames); prefix semantics now. `sftp://` registered as alias of
  `ssh://`. Local walk with `--skip` no longer dereferences nil FileInfo on stat-failed entries.
- **Hidden double download eliminated**: absent targets skip both-side checksum probes; measured
  ~2.8× faster first pull of sub-10 MiB files on a bandwidth-capped link.

### Verified (on top of v0.2.2)

- Old-vs-new parity matrix across scenarios (byte-identical outputs) for the buffered-copy and
  probe-skip changes.
- Controlled benchmarking: absent-target probe skip ≈2.8× faster first pulls; buffered copies neutral
  within noise; hard ~1 MB/s path cap established independently — recorded so future optimization
  targets real bottlenecks only (range-parallel work stays parked until a production link proves
  RTT-bound).
- Stability suite: consecutive sftp pulls with zero failures across a full day including degraded
  windows (degradation manifests as slowdown, never failure/corruption); fault-injection tests for
  mid-stream death healing at exact offsets and bounded give-up. Live wire-pull drill pending in
  production (test box runs internal-sftp).

## [0.2.2] - 2026-12-15

Test-host deployment line (deployed to the E:/data/NODE test host; not individually tagged —
built from the development tree, git hash recorded in the binary's `--version` output).

### Added (shipped in this version)

- Per-file resume state ledger with atomic persistence and verified partial resume.
- ssh/config-style credential configuration (`${VAR}` expansion, config/env indirection so passwords
  never touch argv or percent-encoded URIs).
- sftp download resilience: read-stream auto-reconnect at consumed offsets (exponential backoff)
  plus OpenSSH-style keepalive probes against idle drops.

### Fixed (shipped in this version)

- Repository did not compile on `main` (`File.Name()` lost in an old merge); restored, CI added as guard.
- >10MB head+tail MD5 tails were never read on s3/ftp — validation could then never match and every
  run re-transferred large files; probes switched to `io.ReadFull` across all backends.
- Same-size mismatch appends that doubled/corrupted targets (H2 class) — now rewritten from scratch.
- Nil-pointer panic pushing to not-yet-existing sftp targets.
- Windows local paths broke URI parsing fatally (`file://C:\...`).

## [0.2.1] - 2026-12-15

Test-host deployment (replaced v0.1.1 on the same host; backup kept alongside). Carried the initial
batch of review remediation: compilation repair, MD5 tail-read fixes for s3/ftp, equal-size resume
corruption fix, local fd leak and HTTP response-body leaks — details consolidated in the [0.2.2]
entries above (development-line versions were superseded rapidly; this stub exists so the deployed
version sequence 0.1.1 → 0.2.1 → 0.2.2 remains traceable).
