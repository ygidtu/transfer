# transfer

Personal tool used for transfer files between servers.

---

## 0. Resume & state ledger

Transfer keeps a per-file ledger so repeated runs can skip completed work and interrupted
transfers resume from verified offsets instead of guessing. The ledger is always placed next
to the local side of the transfer — it never writes to your home directory or any hidden default:

- Download (local target): `<target dir>/state.json`
- Upload (remote target, local source): `<source dir>/state.json`
- Neither side local: no ledger; transfers fall back to the legacy behavior with a warning.
- `TRANSFER_STATE_PATH` env var overrides everything (tests / special deployments).

Notes:

- The filename `state.json` is reserved: it is always excluded from directory listings, so a
  stale ledger left in a synced folder will never be transferred as data. Avoid keeping real
  data files named `state.json` in folders you sync with this tool.
- Schema is versioned (`version` field). An unrecognized/corrupt state file degrades to a
  fresh ledger (with a warning) — transfers are never blocked by state problems.
- A run records a `done` entry (source size+mtime signature, target size) for each finished file;
  the next run skips files whose signature still matches — without re-reading anything.
- Before resuming an interrupted file the tool reads the first 8KB of both sides and appends only
  if the heads match: a stale/foreign target is detected and rewritten instead of corrupted.
- Lifecycle: when a whole run finishes with zero failures the ledger file is deleted automatically —
  no leftovers in your folders. It survives an interrupted or partially failed run, exactly when
  the next attempt benefits from it; plain size-based resume also keeps working without any ledger.
- Legacy behavior is preserved: when no ledger entry exists, an interrupted partial file is
  resumed by size as before (with a warning), so upgrading does not change existing workflows.

Known limitation: for files >10MB the checksum covers only head+tail (`capacity/2` bytes each);
chunk-level parallel resume with per-chunk digests is on the roadmap and layers onto this ledger.

---

## 1. Installation

### 1.1 pre-build binary

Please download the pre-build binary from [releases page](https://github.com/ygidtu/transfer/releases) according to your system and cpu platform

### 1.2 compile from source

1. first, please install golang (v1.26+ as pinned in `go.mod`) according the [official instructions](https://go.dev/doc/install)
   - 国内用户则可从[study golang](https://studygolang.com/dl)下载并按照安装说明安装 
2. second, for users have trouble with download golang packages, please set up GOPROXY following [tutorial](https://goproxy.io/)
3. compile the binary executable by the following code:
   ```bash
   # pull source code from this repo
   git pull git@github.com:ygidtu/transfer.git && cd transfer
   
   # build the binary names transfer 
   go build -o transfer . 
   
   # execute transfer to check the help information
   ./transfer --help
   ```
   
   > or using my build.py script, which only requires python3 to execute
   ```bash
   ./build.py --help             # for help information
   
   ./build.py                    # build binary for your OS and architecture
   ./build.py -p linux -a amd64  # build binary for specific OS and architecture
   ./build.py --all              # build binaries for all supported platforms and architectures              
   ```
   
---

## 2. Usage

### 2.1 Help message

```bash
SYNOPSIS:
    transfer [--bucket|-b <string>] [--config|-c <string>] [--daemon|-d]
             [--debug] [--help|-h] [--input|-i <string>] [--n-jobs|-n <int>]
             [--output|-o <string>] [--proxy|-x <string>] [--rsa|-r <string>]
             [--scp] [--server|-s <string>] [--skip] [--version|-v] [<args>]

OPTIONS:
    --bucket|-b <string>    the bucket name of aws s3, use first bucket as default in buckets lis (default: "")

    --config|-c <string>    path to an ssh/config-style credentials file (username/password/port/identity per host);
                            searched also via TRANSFER_CONFIG env and ./transfer.conf when omitted (default: "")

    --daemon|-d             run transfer in daemon mode (default: false)

    --debug                 show more info (default: false)

    --help|-h               show help information (default: false)

    --input|-i <string>     the source file path;
                            the remote path should be [http|ftp|ssh|s3]://user:password@ip:port/path (default: "")

    --n-jobs|-n <int>       number of threads to use (default: 1)

    --output|-o <string>    the target file path;
                            the remote path should be [http|ftp|ssh|s3]://user:password@ip:port/path (default: "")

    --proxy|-x <string>     the proxy to use [http, socks5 or ssh://user:passwd@host:port]; 
                            the http support http/socks5 proxy
                            the ssh support socks5 and ssh proxy
                            the aws s3 support http proxy (default: "")

    --rsa|-r <string>       path to private key file (default ~/.ssh/id_rsa; a config IdentityFile takes precedence when this flag is not set) (default: "")

    --scp                   transfer through scp instead of sftp (default: false)

    --server|-s <string>    the server host url and port (default: "")

    --skip                  skip hidden file (default: false)

    --version|-v            show version information (default: false)
```

### 2.2 command line usage

```bash
# copy file in same machine
transfer -i test_data/testfile.txt -o test_data1

# push file from local machine to remote with sftp
transfer -i test_data/testfile.txt -o ssh://user:password@ip/home/zhang

# push file from local machine to remote with ftp
transfer -i test_data/testfile.txt -o ftp://user:password@ip

# pull file from remote machine to local with ftp
transfer -o test_data/ -i ftp://user:password@ip

# start remote http server
transfer --server http://0.0.0.0:8080 -i test_data

# pull file from remote machine with http
transfer -i http://127.0.0.1:8080/testfile.txt -o test_data2

# push local files to the root directory of first bucket with s3's default profile
# (use "s3://" — a bare "s3" without :// is currently treated as a local path)
transfer -i test_data/ -o "s3://"

# push local files to the specific path of first bucket with s3's specific profile
transfer -i test_data/ -o s3://profile/path

# push local files to the specific path of specific bucket with s3's specific profile
transfer -i test_data/ -o s3://profile/path --bucket bucket

# pull files from the specific path of specific bucket with s3's specific profile to local
transfer -i s3://profile/path --bucket bucket -o test_data

# transfer also support neglect th -i and -o, 
# transfer will take 1st positional argument as source, the last one as target
transfer test_data s3://profile/path
```

> Note: transfer only support transfer files between local and aws s3, and the aws s3 credentials required to be properly configured between running transfer

> for linux users, the aws credential located at $HOME/.aws/credentials, and it should be:
```ini
[default]
aws_access_key_id = xxx
aws_secret_access_key = xxx
endpoint_url = http://host:port
region = ap-east-1

[profile1]
aws_access_key_id = xxx
aws_secret_access_key = xxx
region = ap-east-1
```

> **region is required by AWS SDK for Go v2**    
> more information please check the [official documents](https://docs.aws.amazon.com/cli/latest/userguide/cli-configure-files.html)

---

## 3. Credentials & host configuration (recommended)

Embedding `user:password@host` in URIs has two problems: passwords containing special
characters (`@ : / # ?`) must be percent-encoded to parse at all, and they leak into the
process list (`ps`). The config file keeps credentials out of the command line entirely.

### 3.1 Config file (ssh/config style)

Search order — first existing file wins:

1. path given by `--config` / `-c` (must exist; typos are fatal, not ignored)
2. `$TRANSFER_CONFIG` environment variable (`~` is expanded)
3. `./transfer.conf` in the current directory
4. OS config dir: macOS `~/Library/Application Support/transfer/config`, Linux `~/.config/transfer/config`

The tool only ever *reads* this file — it never creates it anywhere.

```ssh-config
# full-line comments start with #; a " #" (space before hash) starts an inline comment,
# so passwords containing '#' are safe as long as no space precedes it

Host backup bastion-1            # one or more alias/host tokens per block
    HostName   10.0.0.5          # optional real address; see matching rules below
    Port       21                # filled in when the URI has no port
    User       ftpuser
    Password   ${FTP_PW}         # ${VAR} and ${VAR:-fallback} are expanded from env

Host workbox
    User            deploy
    IdentityFile    ~/.ssh/id_work     # sftp private key (~ supported)
```

Matching & precedence rules (per endpoint, applied independently to source/target/proxy):

- A `Host` token matches the URI's host case-insensitively; first matching block wins.
- Values **fill gaps only** — anything explicitly written in the URI always wins (full backward compatibility).
- If the URI host is not an IP literal and the block defines `HostName`, the address is resolved to it — so `-o ssh://workbox/data` works like ssh aliases do. IP literals are never rewritten.

### 3.2 Environment variables

| Variable | Purpose |
|----------|---------|
| `TRANSFER_USERNAME` / `TRANSFER_PASSWORD` | global fallback credentials for endpoints left without any (lowest priority, after URI and config) |
| `${VAR}` inside config values | per-host secrets that never touch disk or argv |
| `TRANSFER_CONFIG` | override the config file location |
| `TRANSFER_STATE_PATH` | override the resume ledger location (see section 0) |

Priority chain: **URI inline credentials > matched config block > global env fallback.**
Passwords are never printed to logs at any stage.

---

## 4. Resilience behavior & known limitations

### What happens when the network hiccups mid-transfer

- **sftp reads self-heal**: if a download stream breaks, the client reopens the remote file and
  seeks back to the consumed offset automatically (exponential backoff, ~minutes of retries).
  The transfer continues transparently — progress does not rewind. Only after sustained failure
  is the file marked failed; the ledger then makes the next run resume it safely.
- **SSH keepalive** probes every 15s so NAT/firewalls don't silently drop idle connections
  during slow phases of large transfers.
- **Interruption never corrupts**: SSH's per-packet MAC turns wire errors into hard errors, and
  before any resume the tool verifies the first 8KB of target against source; a stale or foreign
  file is rewritten from scratch instead of appended-to.

### Known limitations (roadmap items)

- Files >10MB are checksummed by head+tail only (`capacity/2` bytes each side); corruption in
  the middle would not be detected by validation alone. Chunk-level digests are planned on top
  of the state ledger schema (versioned for this).
- A *silently* half-open TCP connection (peer vanishes without RST) is only eventually noticed
  via OS-level retransmission timeouts; fully fixing this needs an sftp implementation with
  per-request deadlines.
- Multiple processes writing the same ledger do not merge entries (last writer wins). Give each
  concurrent task its own target/source directory, or set `TRANSFER_STATE_PATH` per process.
- Ledger files are deleted automatically after a fully successful run; they only persist when a
  run was interrupted or had failures — exactly when the next attempt benefits from them.