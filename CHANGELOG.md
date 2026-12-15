# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Planned

- Chunk-level parallel resume with per-chunk digests (layers onto the state ledger schema) —
  **only after measuring a production link**: benchmarking proved capped-bandwidth paths gain
  nothing from added concurrency, while RTT-bound links would gain up to N streams
- S3 multipart upload for large objects
- Per-request deadlines for sftp reads (silent half-open connection hardening)

## [0.2.4] - 2026-12-15

### Added

- **sftp session-level self-heal**: when the whole SSH transport dies mid-download (the dominant
  failure mode on flaky links — file-level reopen alone cannot recover it), `retryReader` now
  triggers a full session re-dial (`ensureReconnected`, serialized across workers with an
  in-lock liveness probe to avoid duplicate dials) and resumes transparently from the consumed
  offset. Bounded give-up preserves failure accounting for the ledger's next-run resume.

### Verified (stability evidence, test env 10.126.126.5)

- Self-heal logic covered by fault-injection unit tests: mid-stream transport death heals with
  exact-offset resumption; persistent outage surfaces an error within bounded retries instead of
  looping forever. A live wire-pull drill on the shared test box was not feasible (sshd runs
  internal-sftp — no killable per-connection process; client-side surgical disconnect would need
  root firewall access) — recommend a one-time manual cable/Wi-Fi pull drill in production.
- Stability suite, 8 consecutive sftp pulls of a 10 MiB file: **0 failures**, elapsed
  min/med/p90/max = 9.6 / 10.0 / 10.2 / 10.2 s (±3%), throughput 1.03–1.10 MB/s. Across the
  whole day's sessions (~25 pulls incl. degraded-link windows at ~0.5 MB/s) there were **zero**
  failed transfers — degradation manifests as slowdown, never as failure or corruption.

## [0.2.3] - 2026-12-15

### Added

- **Test environment one-click deployer** (`scripts/deploy_transfer_env.py` + `scripts/testenv/`):
  brings up FTP (pyftpdlib, bootstrapped in an isolated venv when the system python lacks pip),
  static HTTP and SFTP servers on a remote test box under a single base directory, generates
  deterministic seeded fixtures with a checksum manifest — including a "twin pair" whose heads
  and tails are identical by design to exercise >10 MiB head+tail checksum semantics — and runs
  an md5-verified three-protocol smoke matrix with throughput reporting. Manual verification
  playbook: `scripts/testenv/README.md`.

### Changed

- **Buffered copies (512 KiB instead of `io.Copy`'s default 32 KiB, `copyBuffered`)**: fewer
  syscalls on every copy path and, for pkg/sftp sources, oversized read buffers fan out into
  concurrent RTT-overlapping READ requests (library default concurrency: 64). Measured effect
  on the test link was **neutral within noise** — a controlled experiment showed that path is
  hard-bandwidth-capped (~1 MB/s; three parallel transfers and a raw `ssh cat` control all hit
  the same wall), where protocol pipelining cannot help. Kept for syscall reduction and for
  RTT-bound peers where the fan-out does apply; *no claim of throughput gain on capped links.*

### Fixed / improved efficiency

- **Hidden double-read on first transfers eliminated**: when the target does not exist, both-side
  checksum probes are skipped entirely (previously the source was fully read — over the network
  for sub-10 MB files — just to fail an impossible comparison). Target existence is probed once
  and reused. Data semantics unchanged; existing-target validation path untouched.

The following protocol-level defects were surfaced by bringing up the new test environment and
are fixed in this release (all reproduced end-to-end before/after):

- **HTTP client mode could not talk to third-party static servers at all**: it `os.Stat()`ed the
  remote path locally (fatal when absent — review item H8), derived its "root" from the whole URI
  path and then shredded file paths with cutset-based `strings.TrimLeft` until Path became empty,
  and required a proprietary `/list` JSON endpoint. Now: credential-free base-URL semantics,
  root fixed to "/", HEAD-probe size fallback for plain static servers (review README example
  finally works). Paired transfer-server mode keeps serving/using its own endpoints.
- **FTP single-file sources failed with "file does not exist"** against MLSD-style servers: stat
  relied solely on listing the full path, which such servers don't echo. Replaced by a three-tier
  probe (SIZE command → parent-dir LIST match → direct LIST). Also fixes metadata used for
  resume offsets and upload-side checks.
- **Path mapping corrupted relative single-file names**: `GetTarget` used
  `strings.Replace(path, Dir(...), "", 1)`; when the source dir is "." this ate the first dot of
  the filename (`rand_8.bin` → `rand_8bin`). Prefix semantics with fallback now.
- **`sftp://` URIs rejected** although all documentation uses them: registered as an alias of
  `ssh://`.
- Leaked `/list` response body in the HTTP client (connection reuse starvation under load).

### Verified

- Old-vs-new binary parity across a scenario matrix (file→dir, nested/unicode/space paths,
  same-size dirty rewrite, fragment resume): outputs byte-identical (`diff -r` clean).
- New regression tests: copy-buffer boundary sizes incl. random content; large-buffer fault
  injection through `retryReader`; absent-target probe-skip assertions (both directions);
  full suite green under `-race`.
- Three-protocol smoke against the deployed test environment (10.126.126.5): **9/9 PASS** with
  md5 verification; measured baseline on that link: sftp ≈ 0.6–1.3 MB/s, ftp ≈ 0.7–1.3 MB/s,
  http ≈ 0.7 MB/s (single stream).
- Controlled A/B benchmarking on the same link (interleaved old-vs-new binaries, n=7 for large
  files): buffered copies neutral within noise; **absent-target probe skip measured ~2.8x faster
  first pull of a <10 MiB file** (≈26 s → ≈9 s) because it removes the hidden full source read —
  on a bandwidth-capped link, removed bytes translate linearly into wall time. A three-way
  parallel-transfer probe plus raw `ssh cat` control established the path's hard ceiling at
  ~1 MB/s: per-file range-parallel engines ([Unreleased]) will NOT help on capped paths and
  should only be scheduled after measuring the production (genbox) link, where the bottleneck
  may instead be RTT/request-bound.

## [0.2.2] - 2026-12-15

### Added

- **sftp read resilience**: remote read streams now auto-reconnect and resume from the consumed
  offset on network drops (`retryReader`, exponential backoff capped at 30s, bounded retries).
  Downloads survive flaky networks transparently — progress does not rewind; only sustained
  failure surfaces as a failed file for the next run's ledger-assisted resume.
- **SSH keepalive**: OpenSSH-style `keepalive@openssh.com` probes every 15s prevent NAT/firewall
  idle disconnects during slow phases of large transfers (`x/crypto/ssh` has no built-in option;
  implemented per its documented recipe).

## [0.2.1] - 2026-12-15

### Fixed

- **Windows local paths**: bare local arguments were wrapped as `file://C:\...`, which made
  `url.Parse` fail fatally (`invalid port`). Local paths are now URI-encoded correctly per
  platform; POSIX output is byte-identical to before (verified by regression tests).
  Found via on-device smoke test on Windows (genbox) during release verification.

## [0.2.0] - 2026-12-15

### Added

- **Resume state ledger** (`state.json`): per-file `done` records keyed by source signature
  (size + mtime) and target size enable zero-read skipping on repeat runs; the file is placed in
  the local side of each transfer — download: `<target dir>`, upload: `<source dir>` — never in
  the home directory. Versioned schema with atomic tmp+rename persistence; corrupt/unreadable
  state degrades to fresh-ledger behavior instead of failing transfers. The ledger is deleted
  automatically after a fully successful run and survives interrupted/failed runs for the next
  attempt. `state.json` is a reserved filename excluded from directory listings so stale ledgers
  are never synced as data. Override location with `TRANSFER_STATE_PATH`.
- **Credential indirection (ssh/config style)**: per-host username/password/port/identity from
  a config file (`--config`/`-c`, `$TRANSFER_CONFIG`, `./transfer.conf`, OS config dir) or the
  global `TRANSFER_USERNAME`/`TRANSFER_PASSWORD` fallback; `${VAR}` / `${VAR:-default}` expansion
  keeps secrets out of disk and argv. URI-inline credentials always win (backward compatible).
  Non-IP host tokens resolve via `HostName` like ssh aliases. See README §3.
- **CI pipeline** (GitHub Actions): gofmt/vet/build + `go test -race` on ubuntu/macos, plus a
  five-target cross-compilation matrix (linux/darwin/windows × amd64/arm64).

### Fixed

- **Build was broken on `main`**: `File.ShortID()` referenced a `Name()` method lost in the
  Dec 2023 merge; added it back. First CI run now guards against regressions of this class.
- **Large-file MD5 tail never read (S3 & FTP)**: for files >10MB both clients opened the tail
  range and closed it without reading, so checksums became `head + zeros` — validation could
  then *never* match local head+tail digests and every run re-transferred all large files.
  All four backends now use `io.ReadFull` for head/tail probes (also fixes short-read flakiness).
- **Same-size corruption on resume**: when source and target had equal sizes but different
  content, the old logic appended source after target, doubling and destroying it. Equal size
  with mismatching checksums now rewrites from scratch; resuming an unverified pre-existing file
  is decided by a live 8KB head comparison rather than blind trust in sizes or past records.
- **Nil-pointer panic pushing to new sftp targets**: `Lstat` of a non-existent remote path was
  dereferenced without an error check.
- **fd leak on local large-file MD5** (double `os.Open`, unchecked error) and leaked HTTP
  response bodies in the http client's `exists`/`mkdir`.
- **Daemon mode used dead connections after days**: replaced the unmaintained
  `whiteshtef/clockwork` fork (last push 2020) with an equivalent stdlib scheduler; transfers
  re-run daily at 12:30 as before.

### Changed

- Dependencies refreshed (`golang.org/x/net`, `golang.org/x/crypto`, zap, progressbar); go
  directive raised to the versions those require; direct/indirect requires corrected (`ini.v1`).
- Resume decisions are now explicit and tested: `decideWrite` + on-the-fly prefix verification
  replace the previous size-only heuristics. Legacy pre-ledger partial files still resume, but
  only after their head bytes verify against the source.
- Error message for unparseable URIs now explains percent-encoding requirements and points to
  the config/env indirection instead of failing cryptically on special characters.

### Deprecated / removed notes

- The `--scp` flag never used the SCP protocol (it only toggles sftp concurrent extensions); it
  is kept as-is for compatibility, semantics unchanged.
