# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Planned

- Chunk-level parallel resume with per-chunk digests (layers onto the state ledger schema)
- S3 multipart upload for large objects
- Per-request deadlines for sftp reads (silent half-open connection hardening)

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
