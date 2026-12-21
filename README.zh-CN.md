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
| `ssh`、`sftp` | `ssh://[user[:password]@]host[:port]/远程路径` | 端口默认 22；认证建议走[配置文件](#配置文件sshconfig-风格)或密钥而非内联密码；`sftp://` 是 `ssh://` 的别名；所有来源都未给出用户名时回退为当前 OS 账户名 |
| `ftp` | `ftp://[user[:password]@]host[:port]/目录` | 端口默认 21；LIST 与 MLSD 风格服务器均兼容 |
| `http`、`https` | `https://host:端口/路径` | 只读：任意静态服务器都可作为单文件源；目录列举仅支持与配对传输服务协议（见[示例](#配对-http-服务模式)） |
| `s3` | `s3://profile[/key前缀]` | `profile` 选择 AWS 配置档——所需的确切文件布局见 [S3 一节](#s3--minio-兼容存储)；不带 `://` 的裸写法 `s3` 会被当作本地路径而非 scheme |

## 凭证与代理

请先读本节再看示例：本节定义的别名（`workbox`、`backup`…）就是后面每条示例命令使用的东西。URI 里内联 `user:password` 依然处处可用（向后兼容），但有两个代价：特殊字符必须 percent-编码（`@ : / # ?`），且密码会经由进程列表被同机任何用户看到。配置文件把这两个问题都消掉——配置好之后，URI 只负责描述"在哪里"。

### 配置文件（ssh/config 风格）

工具按以下顺序查找凭证配置——**取第一个存在的文件**；此文件永远只读，绝不在任何位置创建或改写：

1. `--config/-c <路径>` ——显式指定；必须存在，写错路径直接报错而非静默忽略
2. `$TRANSFER_CONFIG` 环境变量（支持 `~` 展开）
3. 当前工作目录下的 `./transfer.conf`（适合按项目覆盖）
4. 系统配置目录：macOS `~/Library/Application Support/transfer/config`、Linux `~/.config/transfer/config`、Windows `%AppData%\transfer\config`
5. OpenSSH 自身的 `~/.ssh/config` ——**仅作末位兜底**，采用下文所述的宽容解析模式

第 5 项意味着你为 ssh 已有的别名在这里零复制可用：当前四级都无匹配时，`sftp://ss/...` 中的 `ss` 会经由既有 OpenSSH 配置解析。该文件是为用户面向 OpenSSH 而写的，因此**唯独它享受宽容待遇**——无法识别的指令跳过（`--debug` 下可见日志）而非让整个工具失败；`Host`、`HostName`、`User`、`Port`、`IdentityFile` 照常映射；单跳写法 `ProxyJump <主机>[:端口]` 会转换为等价的按主机 `Proxy ssh://<主机>`。多跳链式 ProxyJump 会被报告并忽略（绝不猜其中任何一条腿）；解析在首个 `Match` 行处停止，条件段配置永远不会泄漏到其他主机头上。你自己的 transfer 专用文件保持严格语义：未知指令依旧是致命的 typo 防线。

创建一次即可，例如：

```bash
mkdir -p ~/.config/transfer && ${EDITOR:-vi} ~/.config/transfer/config
```

格式为 ssh/config 块结构；整行注释以 `#` 开头，" #"（空格加井号）开启行内注释——因此密码中含 `#` 是安全的：

```ssh-config
Host backup bastion-1               # 一个块可以挂多个别名 token
    HostName   192.0.2.10           # 别名背后的真实地址（见匹配规则）
    Port       21                   # 仅在 URI 未写端口时补全
    User       ftpuser
    Password   ${FTP_PW}            # ${VAR} / ${VAR:-默认值}，从 shell 环境展开

Host workbox                        # ← 下文所有示例使用的别名
    HostName   w.example.com
    User       deploy
    IdentityFile ~/.ssh/id_work     # ssh/sftp 私钥（支持 ~）
    # Proxy      ssh://jump.example.com    # 可选：让该主机的连接经跳板代理（见"代理"小节）
```

### 最小完整示例

三样东西同屏对照、同一个主机 token——这就是全部用法：

```ssh-config
# 1) ~/.config/transfer/config（或 ./transfer.conf；查找顺序见上）
Host workbox
    User     deploy
    Password ${WORKBOX_PW}          # 值来自环境变量，配置里永远不放真实密码
```

```bash
# 2) 在 shell 中导出密钥（由 rc 文件或你惯用的密管工具加载）
export WORKBOX_PW='…'
```

```bash
# 3) 执行传输——命令行上没有任何密码；"workbox"命中上面的块
transfer -i report.pdf -o sftp://workbox/data/reports/
```

### 具名端点（跨协议一行式传输）

Host 块可以描述一个**完整端点**——协议加默认路径——于是传输两端都能用名字引用：

```ssh-config
Host lab
    Protocol     ssh             # ssh|sftp|ftp|http|https|s3|file（缺省ssh）
    HostName     lab.example.org
    User         deploy
    IdentityFile ~/.ssh/id_lab
    BasePath     /data/dumps     # 该端点的默认落点路径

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
transfer -i lab:/run21 -o store:/2026    # 追加拼接：/data/dumps/run21 → /srv/uploads/2026
transfer -i lab -o ./local-backup        # 具名端点与普通本地路径随意混用
```

形态规则——设计目标是让 typo 永远不可能静默写错地方：

- `alias:/abs/path` 必须是已配置别名；未知名字直接硬报错（绝不回落成本地路径）。
- 裸 `alias` 命中配置块则按端点解析，未命中保持原有的本地路径语义（完全向后兼容）。每次解析都会播报：`endpoint "lab" resolved via config: ssh://lab.example.org:22/data/dumps`。
- 单字母前缀（`c:/...`）永远按盘符看待，不进别名通道。
- `s3` 形态下块的 `HostName` 即 AWS profile 名、`BasePath` 即 key 前缀；凭证/keepalive/代理各指令对具名端点与对 URI 完全同效。

### 主机匹配规则

对源、目标以及代理端点分别独立生效：

- `Host` token 与 **URI 中书写的 host 原文**匹配（因此别名如 `sftp://workbox/…` 在地址解析前即命中）；比较不区分大小写；**首个匹配的块生效**。
- 逐 token 精确匹配——**不支持任何通配符**：ssh 风格的 `Host *.example.com` / `Host *` 不被支持、永远不会命中。
- 配置值**只填空缺**——URI 中显式写出的内容始终优先（完全向后兼容）。
- URI host 不是 IP 字面量且块内定义了 `HostName` 时，地址解析为它——于是 `-o ssh://workbox/data` 与 ssh 别名行为一致；IP 字面量永不被改写。
- `ssh://` 端点在所有来源都未给出用户名时，最后兜底使用当前 OS 账户名（这就是有时裸写 `ssh://host/...` "莫名能用"的原因）。

### ${VAR} 变量展开

配置值支持 `${NAME}` 与 `${NAME:-默认值}`，**只从 shell 环境变量展开**——配置文件内没有 include/source 机制；变量名须形如 `[A-Za-z_][A-Za-z0-9_]*`。引用了未设置且无默认值的变量时会产生日志告警（只报名字、绝不打印值），该字段置空。排查认证问题时加 `--debug`，观察诸如 `host workbox: password filled from config (value hidden)` 的日志行即可确认块确实命中。

### Keepalive 调节（按主机，OpenSSH 同名指令）

ssh/sftp 连接默认每 **15 秒**发送一次 `keepalive@openssh.com` 探测；**连续 3 次**失败即拆掉该传输层——死连接随即进入既有恢复轨道（读侧重拨续传；写侧快速失败落入账本）。按主机用 OpenSSH 同名指令调节，专用文件与 `~/.ssh/config` 均被认可：

```ssh-config
Host somebox
    ServerAliveInterval   30    # 每30秒探测；0 = 完全关闭探测
    ServerAliveCountMax   5     # 连续5次失败后拆链
```

### 代理

一个端点实际使用的代理按以下优先级解析，高者生效：

1. 匹配配置块的 `Proxy` 指令——按主机指定，例如在 `Host nat-files` 下写 `Proxy socks5://127.0.0.1:1080`
2. `--proxy/-x <uri>` ——作用于本次运行涉及的端点
3. `$TRANSFER_PROXY` 环境变量——全局兜底

三处都没有 → 直连，与引入代理能力之前的行为完全一致。无论来源是哪一个，跳板/代理端点自身都会享受同一套凭证补全：裸写 `-x ssh://jump.example.com` 也能通过它自己的 Host 块或 `TRANSFER_USERNAME/PASSWORD` 补齐全部认证信息，argv 中始终无秘密。格式非法的代理 URI 快速失败，且错误信息绝不回显 URI 原文（其中可能内嵌密码）。

各端点可接受的 scheme——为一种类型配置的代理**不会**悄悄套用到另一种类型上（对 HTTP 源使用 `-x ssh://…` 是配置错误而非回退直连）：

| 端点 | 可接受代理 scheme | 行为 |
|------|-------------------|------|
| ssh / sftp | `ssh://`、`socks5://` | 经由第二条 SSH 会话在跳板上拨号；其余 scheme 显式拒绝 |
| http(s) 源/目标、S3 | `http://`、`https://`（运行库支持时也可 SOCKS） | 经标准 HTTP transport 应用 |

### 环境变量

| 变量 | 用途 |
|------|------|
| `TRANSFER_USERNAME` / `TRANSFER_PASSWORD` | 所有来源都未给出凭证的端点之全局兜底 |
| `${VAR}`（配置值内） | 按主机展开 shell 环境中的秘密（见上节） |
| `TRANSFER_CONFIG` | 覆盖配置文件查找位置 |
| `TRANSFER_PROXY` | 代理的全局兜底（最低优先级） |
| `TRANSFER_STATE_PATH` | 覆盖状态账本位置（见[续传与完整性](#续传与完整性)） |

两条完整优先级链——凭证：**内联 URI > 匹配配置块 > 环境变量兜底 > OS 用户**（仅 ssh）；代理：**配置块 Proxy > `-x` > `$TRANSFER_PROXY`**。密码在任何阶段都不进日志。ssh 私钥默认查找是平台感知的（`~/.ssh/id_rsa`；Windows 为 `%USERPROFILE%\.ssh\id_rsa`）。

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

以下示例全部使用[配置文件](#配置文件sshconfig-风格)一节定义的别名；按需替换为你自己的 token 或显式 URI。文中占位地址均为文档专用（RFC 保留网段与 `.example.com`）。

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
- 静默半开 TCP 连接（对端消失且无 RST）现由 keepalive 探测识别并主动拆链（默认 ~45 秒判死：15s × 3 次连败；可按主机调节，见 [Keepalive 调节](#keepalive-调节按主机openssh-同名指令)）。仍在路线图上的是 sftp 层的按请求截止时间——让每个操作自身有界，而非仅依赖探测节奏。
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
