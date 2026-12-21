# transfer

[![CI](https://github.com/ygidtu/transfer/actions/workflows/ci.yml/badge.svg)](https://github.com/ygidtu/transfer/actions/workflows/ci.yml)

English | [简体中文](README.zh-CN.md)

**SFTP/SCP、FTP、HTTP(S)、S3 全协议文件传输工具**——单一二进制、统一命令行，中断后可验证续传。

```bash
transfer -i report.pdf          ssh://workbox/data/reports        # 推送到服务器（主机名来自配置）
transfer -i sftp://workbox/dump ./backups                         # 从服务器拉取（同一别名双向可用）
transfer -i release.iso         https://mirror.example.com/pub/big -o downloads/   # 抓取任意静态 HTTP 源
transfer -i logs/               "s3://staging/backups"            # 上传到 S3 兼容存储
```

以上命令在按[凭证与代理](#凭证与代理)一节配置完成后即可原样运行——命令行中从头到尾不会出现密码。后文示例中的 `backup` 指 FTP 用途的主机块；请与所用协议对应选择别名（详见下文说明）。

## 为什么选 transfer

日常拷贝命令会在几个真正要紧的地方失效：SSH 连接在 95% 处断开就要整个重传；密码被迫 percent-编码进 URI 并暴露在 `ps` 进程列表里；每个协议一套工具、一套参数。transfer 逐一解决这三类问题：

- **一种语法覆盖多种协议。** `-i`/`-o` 既接受本地路径也接受远程 URI，推送、拉取与本机复制共用同一命令形态（各 scheme 的确切写法见 [URI 格式](#uri-格式)）。
- **验证后续传，而非盲目追加。** 中断的文件只有在两端头部字节现场比对一致后才会续写；过期或"张冠李戴"的目标会被识别并整体重写而不是拼接损坏。每轮运行的状态账本让重复执行完全跳过已完成文件——一个字节都不读。
- **自愈式传输。** sftp 下载在链路中断时自动重连并从已消费偏移继续（[机制细节](#失败行为与限制)）；SSH keepalive 探测防止 NAT/防火墙空闲断连。
- **密钥不落 argv。** ssh/config 风格的配置文件配合 `${VAR}` 展开，让密码远离命令行、日志与进程列表（详见[凭证与代理](#凭证与代理)）。
- **默认即可运维。** 并行 worker（`-n`）、每日守护模式（`-d`）、`--debug` 逐文件决策日志，以及带版本戳的全平台构建（Linux/macOS/Windows × amd64/arm64）。

## 安装

**预编译二进制**：从 [releases 页面](https://github.com/ygidtu/transfer/releases)下载对应平台的版本。每个内置二进制都能自报家门：

```console
$ transfer --version
Current version : ...
Git Commit Hash : ...
UTC Build Time  : ...
Golang Version  : ...
```

**从源码构建**（需按 [`go.mod`](go.mod) 安装 Go 工具链）：

```bash
git clone git@github.com:ygidtu/transfer.git
cd transfer
go build -o transfer .
./transfer --help
```

`build.py`（仅需 python3）封装了发版用的交叉编译矩阵：`./build.py` 构建本机平台，`-p linux -a arm64` 指定目标，`--all` 产出全部支持的目标并通过 ldflags 写入版本信息。模块下载缓慢时可自行配置 GOPROXY 镜像。

## 概念：URI 与端点

传输的两侧（`-i` 源、`-o` 目标）各自都是一个**本地路径**或一条**远程 URI**。也接受位置参数形式——`transfer <source> [<target>]`，第一个位置参数为源、最后一个为目标；两者之间如有其他内容会被忽略，因此只应传恰好两个。

远程到远程的传输按设计经由运行 transfer 的本机中转（数据流经本机）；S3 端点仅支持与本地配对，违反时运行时会显式报错。

### URI 格式

| Scheme | 写法 | 默认值与说明 |
|--------|------|--------------|
| *（本地）* | `./相对路径` 或 `C:\Windows\路径` | 裸路径按各平台规则自动转换为 file URI |
| `ssh`、`sftp` | `ssh://[user[:password]@]host[:port]/远程路径` | 端口默认 22；认证建议走[配置文件](#配置文件放在哪)或密钥而非内联密码；`sftp://` 是 `ssh://` 的别名；所有来源都未给出用户名时回退为当前 OS 账户名 |
| `ftp` | `ftp://[user[:password]@]host[:port]/目录` | 端口默认 21；LIST 与 MLSD 风格服务器均兼容 |
| `http`、`https` | `https://host:端口/路径` | 只读：任意静态服务器都可作为单文件源；目录列举仅支持与配对传输服务协议（见[示例](#配对-http-服务模式)） |
| `s3` | `s3://profile[/key前缀]` | `profile` 选择 AWS 配置档——所需的确切文件布局见 [S3 一节](#s3--minio-兼容存储)；不带 `://` 的裸写法 `s3` 会被当作本地路径而非 scheme |

## 凭证与代理

配置文件在一个地方承担三种职责：每台主机的**凭证**、**连接调优**（代理、keepalive）、以及**具名端点**（协议+默认路径，让 `transfer -i lab -o store` 成为可能）。一个文件、每台主机一个块、每条指令只解释一次——下文全部引用同一份规范示例，不再重复贴片段。


### 配置文件放在哪

查找顺序，取第一个存在的文件——工具永远只读它，绝不在任何位置创建或改写：

1. `--config/-c <路径>` ——显式指定；必须存在，写错路径直接报错而非静默忽略
2. `$TRANSFER_CONFIG` 环境变量（支持 `~` 展开）
3. 当前工作目录下的 `./transfer.conf`（适合按项目覆盖）
4. 系统配置目录：macOS `~/Library/Application Support/transfer/config`、Linux `~/.config/transfer/config`、Windows `%AppData%\transfer\config`
5. OpenSSH 自身的 `~/.ssh/config` ——**仅作末位兜底**，采用宽容解析（未知指令跳过、`ProxyJump` 映射、遇 `Match` 截断；专用文件保持严格、typo 致命）

创建一次即可：

```bash
mkdir -p ~/.config/transfer && ${EDITOR:-vi} ~/.config/transfer/config
```

### 一个文件看懂全部设计

每条指令各出现一次；后文小节只引用这份文件。注释约定：整行注释以 `#` 开头，`" #"`（空格加井号）开启行内注释——密码含 `#` 是安全的，只要前面没有空格。

```ssh-config
Host workbox                        # URI 用法：sftp://workbox/... 自动继承用户/密钥/调优
    HostName          w.example.com
    User              deploy
    IdentityFile      ~/.ssh/id_work        # 按主机私钥（支持 ~）；与 -r 同时存在时以此为准
    ServerAliveInterval 30          # 每30秒探测（默认15；0=关闭探测）
    ServerAliveCountMax   5         # 连续5次失败后拆链（默认3）
    # Proxy           ssh://jump.example.com   # 取消注释即让该主机走跳板

Host backup bastion-1               # 一块多别名；ftp 凭证
    HostName          192.0.2.10
    Port              21            # 仅在 URI 未写端口时补全
    User              ftpuser
    Password          ${FTP_PW}     # ${VAR} / ${VAR:-默认值}，从 shell 环境展开

Host lab                            # 具名端点：可直接 transfer -i lab
    Protocol          ssh           # ssh|sftp|ftp|http|https|s3|file（缺省ssh）
    HostName          lab.example.org
    User              deploy
    IdentityFile      ~/.ssh/id_lab
    BasePath          /data/dumps   # 默认路径；lab:/run21 在其后拼接

Host store                          # 具名端点：可直接 transfer -o store
    Protocol          ftp
    HostName          files.example.net
    Port              2121
    User              svc
    Password          ${STORE_PW}
    BasePath          /srv/uploads

Host nat-files                      # 经本地 SOCKS 入口到达的主机
    HostName          198.51.100.7
    User              svc
    Password          ${NAT_PW:-default-pw}
    Proxy             socks5://127.0.0.1:1080
```

### 指令总表

| 指令 | 作用 |
|------|------|
| `Host` tokens | 开启一个块；与 URI host 精确匹配（大小写不敏感），**首块生效**，从不支持通配符 |
| `HostName` | 别名背后的真实地址；IP 字面量 URI 永不被改写 |
| `Port` | 默认端口，仅在 URI 省略时补全 |
| `User` / `Password` | 凭证；值支持 `${VAR}`；绝不进日志 |
| `IdentityFile` | 该主机的 ssh 私钥（`~` 展开）；优先于 `-r` |
| `Proxy` | 按端点的代理 URI——可用 scheme 取决于端点类型（见[代理](#代理)） |
| `ProxyJump` | OpenSSH 单跳写法，**仅** `~/.ssh/config` 中认可（映射为 `Proxy ssh://host`） |
| `ServerAliveInterval` / `ServerAliveCountMax` | keepalive 探测秒数 / 连败拆链次数（默认 15 / 3；`Interval 0` 关闭） |
| `Protocol` + `BasePath` | 把别名升级为完整具名端点（见[用法](#用法端点形态)） |

### 匹配规则

对源、目标以及代理端点分别独立生效：

- `Host` token 与 **URI 中书写的 host 原文**匹配（别名在地址解析前即命中）；大小写不敏感；首块生效。
- 逐 token 精确匹配——**不支持任何通配符**：`Host *.example.com` / `Host *` 永远不命中。
- 配置值**只填空缺**——URI 里显式写出的内容始终优先。
- 非 IP 的 host 经 `HostName` 解析，`ssh://workbox/data` 与 ssh 别名行为一致。
- `ssh://` 端点所有来源都没有用户名时，兜底为当前 OS 账户（裸写 `ssh://host/...` 有时"莫名能用"即因于此）。
- `${VAR}` 仅从 shell 环境展开（无 include/source 机制；名字形如 `[A-Za-z_][A-Za-z0-9_]*`）；未设置且无默认值会按名字告警并置空——加 `--debug` 看诸如 `host workbox: password filled from config (value hidden)` 的日志行即可确认块确实命中。

### 用法：端点形态

**URI 形态**——任何块都可支撑一条 URI：块供凭证/调优，URI 供路径：

```bash
transfer -i report.pdf -o sftp://workbox/data/reports/      # 用户+密钥来自上面的 workbox 块
transfer -i export.csv -o ftp://backup/uploads/             # 用户/密码/端口来自 backup 块
```

带环境注入密钥的完整三步——直接用上面的 `store` 块：

```bash
export STORE_PW='…'                          # 秘密只活在环境变量里
transfer -i export.csv -o store:/2026        # → files.example.net:2121，落在 /srv/uploads/2026
```

**具名端点形态**——带 `Protocol`/`BasePath` 的块（上面的 lab、store）可直接用裸名字，路径可选拼接：

```bash
transfer -i lab -o store                 # /data/dumps  →  /srv/uploads
transfer -i lab:/run21 -o store:/2026    # 双侧 BasePath 各自延伸
transfer -i lab -o ./local-backup        # 具名端点与普通本地路径随意混用
```

形态规则——让 typo 永远不可能静默写错地方：`alias:/abs/path` 必须是已配置别名（未知名字硬报错，绝不回落本地）；裸 `alias` 命中块按端点、未命中保持本地路径语义；单字母前缀（`c:/...`）永远是盘符；每次解析都会播报（`endpoint "lab" resolved via config: ssh://lab.example.org:22/data/dumps`）。`s3` 形态下 `HostName` 即 AWS profile、`BasePath` 即 key 前缀。


### 代理

一个端点实际使用的代理按优先级解析：**配置块 `Proxy` 指令**（按主机，如上面的 nat-files 块）→ **`--proxy/-x`**（当次运行）→ **`$TRANSFER_PROXY`**（全局兜底）。三处皆无 → 直连。无论来源，跳板/代理端点自身享受同一套凭证补全：`-x ssh://jump.example.com` 可由它自己的块或 `TRANSFER_USERNAME/PASSWORD` 补齐。非法代理 URI 快速失败且绝不回显 URI 原文。

可用 scheme 取决于端点类型——一种类型的代理绝不会悄悄套用到另一种（对 HTTP 源用 `-x ssh://…` 是错误而非回退）：

| 端点 | 可接受代理 scheme | 行为 |
|------|-------------------|------|
| ssh / sftp | `ssh://`、`socks5://` | 经第二条 SSH 会话在跳板上拨号；其余 scheme 显式拒绝 |
| http(s) 源/目标、S3 | `http://`、`https://`（运行库支持时也可 SOCKS） | 经标准 HTTP transport 应用 |

### Keepalive

ssh/sftp 连接默认每 **15 秒**发送 `keepalive@openssh.com` 探测；**连续 3 次**失败即拆掉该传输——死连接随即进入既有恢复轨道（读侧重拨续传、写侧快速失败落入账本）。按主机用规范文件里展示的 `ServerAlive*` 两条指令调节；`Interval 0` 可为不接受未知全局请求的服务器关闭探测。

### 环境变量

| 变量 | 用途 |
|------|------|
| `TRANSFER_USERNAME` / `TRANSFER_PASSWORD` | 所有来源都未给出凭证的端点之全局兜底 |
| `${VAR}`（配置值内） | 按主机展开 shell 环境中的秘密 |
| `TRANSFER_CONFIG` | 覆盖配置文件查找位置 |
| `TRANSFER_PROXY` | 代理全局兜底（最低优先级） |
| `TRANSFER_STATE_PATH` | 覆盖状态账本位置（见[续传与完整性](#续传与完整性)） |

优先级链——凭证：**内联 URI > 匹配配置块 > 环境变量兜底 > OS 用户**（仅 ssh）；代理：**配置块 Proxy > `-x` > `$TRANSFER_PROXY`**。密码任何阶段不进日志。ssh 私钥默认查找是平台感知的（`~/.ssh/id_rsa`；Windows 为 `%USERPROFILE%\.ssh\id_rsa`）。

## 命令行选项

### Synopsis

```
transfer [options] [--input <src>] [--output <dst>]
transfer <source> [<target>]          # 位置参数形式（见"概念"一节）
```

### 选项表

| 选项 | 说明 |
|------|------|
| `-i`, `--input <uri>` | 源（必填）：本地路径或远程 URI——见 [URI 格式](#uri-格式) |
| `-o`, `--output <uri>` | 传输目标，写法同源；除 `--server` 模式外必填 |
| `-n`, `--n-jobs <int>` | 每轮并行 worker 数（默认 1；FTP 有约束见[已知限制](#已知限制)） |
| `--skip` | 目录枚举时跳过隐藏条目 |
| `--scp` | ssh 会话启用并发读写传输模式 |
| `-c`, `--config <path>` | 指定凭证配置文件路径（覆盖自动查找顺序） |
| `-r`, `--rsa <path>` | ssh 认证私钥；匹配配置块的 `IdentityFile` **始终优先于**本选项，两者皆无时默认 `~/.ssh/id_rsa` |
| `-x`, `--proxy <uri>` | 本次运行的代理——可用 scheme 取决于端点类型（见[代理](#代理)） |
| `-b`, `--bucket <name>` | S3 bucket 覆盖（默认为该 profile 的第一个 bucket） |
| `-s`, `--server <url>` | 以配对 HTTP 协议对外服务一个目录而非传输；此模式不涉及也无需输出端 |
| `-d`, `--daemon` | 每日本地时间 12:30 执行一次（错过的时点顺延到次日），随后驻守日程 |
| `--debug` | 逐文件决策日志；所有级别写 stdout——用 `> run.log 2>&1` 捕获即可（进度条仍留在终端） |
| `-v`, `--version` / `-h`, `--help` | 构建戳信息 / 用法摘要 |

## 示例

以下示例全部使用[配置文件](#配置文件放在哪)一节定义的别名；按需替换为你自己的 token 或显式 URI。文中占位地址均为文档专用（RFC 保留网段与 `.example.com`）。

### 本机复制

```bash
transfer -i project/ -o backup/project-2026      # 递归复制，包含隐藏文件
transfer --skip -i project/ -o backup/clean      # …但排除点文件/点目录
```

### SSH / SFTP（经配置别名）

```bash
transfer -i report.pdf  -o ssh://workbox/data/reports        # 推送单个文件（用户与密钥来自块定义）
transfer -i sftp://workbox/dump -o ./backups                 # 拉取整个目录树
transfer -r ~/.ssh/id_work -i build.tar -o ssh://workbox/incoming   # 显式指定私钥——但若配置同时设了 IdentityFile，则以配置为准
```

### FTP

FTP 端点参与时请保持默认 `-n 1`（[原因](#已知限制)）。凭证经 ftp Host 块提供即可让密码不进 argv：

```bash
transfer -i export.csv      -o ftp://backup/uploads/         # 推送（用户/密码/端口由块供给）
transfer -o ./downloads/    -i ftp://backup/reports          # 拉取
```

仅存的向后兼容旧写法——尽量避免，因为它要对特殊字符 percent-编码且泄漏进进程列表：`ftp://user:pass@example.com:21/path`。

### 配对 HTTP 服务模式

一台机器经 transfer 自有协议对外服务目录，另一台机器拉取。服务端**无需输出路径**（`--server` 豁免 `-o`）。同样的抓取语法也适用于任何第三方静态 HTTP 服务器的**只读单文件**场景：

```bash
transfer --server http://0.0.0.0:8080 -i /srv/share              # 服务方机器
transfer -i http://w.example.com:8080/file.bin -o ./downloads/   # 拉取方机器
transfer -i https://mirror.example.com/pub/big.iso -o ./out/     # 纯静态服务器，仅单文件
```

### S3 / MinIO 兼容存储

本工具要求的布局（已对照 aws-sdk-go-v2 行为核实）：命名 profile 在 `~/.aws/config` 中写作 `[profile <名称>]`；且 **credentials 文件中必须存在同名裸名 section**——否则传输会以 "do no have profile" 直接中止，任何请求都不会发出。region 为 SDK 必填项；本工具额外从 credentials 的该 section 读取 `endpoint_url` 以支持自定义后端：

```ini
; ~/.aws/config ——profile 设置（注意 SDK v2 的命名约定！）
[default]
region = ap-east-1

[profile staging]           ; ← 此处必须带 "profile " 前缀
region = ap-east-1

; ~/.aws/credentials ——同名 section 必须存在；密钥与可选 endpoint_url 都在这里
[staging]
aws_access_key_id     = ...
aws_secret_access_key = ...
endpoint_url          = http://minio.example.net:9000   ; 按设计从这个文件读取
```

```bash
transfer -i dist/  -o "s3://"                               # default profile、第一个 bucket、桶根目录
transfer -i dist/  -o s3://staging/builds                   # 命名 profile + key 前缀
transfer -i s3://prod/snapshots --bucket nightly -o ./out   # 显式拉取并覆盖 bucket
```

### 跳板 / SOCKS 代理

优先使用按主机的 `Proxy` 指令（见[代理](#代理)）；flag 形式把单个代理作用于当次运行：

```bash
transfer -i payload.tar.gz -x ssh://jump.example.com   -o sftp://192.0.2.30/dump/    # 经第二台 SSH 主机跳板
transfer -i payload.tar.gz -x socks5://127.0.0.1:1080 -o ftp://198.51.100.7/uploads  # …或经本地 SOCKS 入口
```

### 每晚无人值守运行

```bash
transfer -d -i sftp://workbox/dumps/ -o /var/backups   # 每日 12:30 执行；错过时点顺延至次日
```

## 续传与完整性

- 每个文件写入前先比对：目标与源一致 → 跳过；否则整体重写**或续传**。续传的硬性前提是现场验证目标确实是源的头部残片（两端各读前 8 KiB 比对）——未经验证或来路不明的目标永远不会被追加。
- 完成的文件记入 JSON 账本，落盘位置始终紧邻传输的本地一侧：下载放 `<目标目录>`、上传放 `<源目录>`；绝不写入 `$HOME`。重复运行对签名（大小+mtime）仍匹配的记录直接跳过——零读取。`TRANSFER_STATE_PATH` 可改道。
- 整轮全部成功后账本自动删除；被中断或有失败的运行会保留它——正是下一次尝试最需要它的时刻。没有账本时，基于大小的普通续传依旧可用。
- `state.json` 是保留文件名：永远不会被当作数据枚举同步，旧版本遗留的账本也不会被传输。

## 失败行为与限制

sftp 下载可跨断网自愈：指数退避重连、Seek 回已消费偏移继续读；进度永不回退；每 15 秒的 keepalive 探测阻断空闲断连。SSH 逐包完整性校验把线路错误变成硬错误而非静默损坏。上传方向在传输层死亡时快速失败——重新执行命令即可，续传/验证机制会接手。任何文件失败的运行都会保留账本供下一轮使用；干净收敛的一轮则将其移除。


### 已知限制

- 即使个别文件失败进程仍以退出码 0 结束（失败以 warning 形式记录）。在退出码聚合落地之前，自动化请以日志/账本存在性为准而不要只看退出状态。
- ≥10 MiB 的文件仅按头部+尾部块校验；严格位于文件中部的损坏无法被发现。分块摘要已规划在账本 schema 之上（版本字段即为此预留）。
- 静默半开 TCP 连接（对端消失且无 RST）现由 keepalive 探测识别并主动拆链（默认 ~45 秒判死：15s × 3 次连败；可按主机调节，见 [Keepalive 调节](#keepalive)）。仍在路线图上的是 sftp 层的按请求截止时间——让每个操作自身有界，而非仅依赖探测节奏。
- FTP 在多个 worker 间共享单条控制连接——FTP 端点请使用 `-n 1`；本地/sftp/http 可自由并行。
- 多进程并发写同一账本不合并（后写覆盖先写）。请给每个任务独立目录，或按进程设置 `TRANSFER_STATE_PATH`。

## 开发与 CI

```bash
go build ./... && go vet ./...       # 编译 + 静态检查（CI 强制两者）
go test -race ./...                  # 全量单测，启用竞态检测
./scripts/deploy_transfer_env.py     # 可选：一键拉起本地 FTP/HTTP/SFTP 测试环境
                                     # （目标机经 TRANSFER_TEST_* 环境变量注入；冒烟矩阵含 md5 校验）
```

CI 在 ubuntu/macos 上运行 gofmt/vet/build 与 `go test -race`，外加五目标交叉编译矩阵，每次 push 全跑。发布历史见 [CHANGELOG.md](CHANGELOG.md)。
