# transfer_testenv — 多协议测试环境部署与核验手册

一键在远端拉起 FTP / HTTP / SFTP 三种协议的测试服务端，并生成**确定性、可复现**的测试文件集。
用于传输功能的回归验证与性能基线测量（脚本：`scripts/deploy_transfer_env.py`）。

> 默认目标机：`zym@10.126.126.5`，远端根目录 `/mnt/data1/zhang/transfer_test`。
> 所有产物都严格位于该目录内（files/ servers/ pid/ logs/ .venv/），不触碰其他路径。

---

## 1. 快速开始（控制机 = 本机）

```bash
# 部署（幂等：重复执行不会重复起服务、默认不重新生成已有文件）
python3 scripts/deploy_transfer_env.py deploy

# 查看服务端状态
python3 scripts/deploy_transfer_env.py status

# 三协议冒烟测试（自动构建本地客户端→逐协议拉取→按manifest校验md5→输出耗时/吞吐表）
python3 scripts/deploy_transfer_env.py smoke

# 生命周期管理
python3 scripts/deploy_transfer_env.py stop
python3 scripts/deploy_transfer_env.py start
python3 scripts/deploy_transfer_env.py clean --purge --yes   # ⚠️ 删除远端整个BASE目录
```

常用变体：

```bash
# 换登录方式（默认已适配 zym@10.126.126.5，无需凭据参数）
python3 scripts/deploy_transfer_env.py --host other.host --user bob --key ~/.ssh/id_work deploy

# 追加性能测试用大文件（可重复；幂等复用已有文件）
python3 scripts/deploy_transfer_env.py deploy --size 64M --size 256M

# 只拉最大文件做吞吐基线（配合 A/C 优化的前后对比）
python3 scripts/deploy_transfer_env.py smoke --perf

# 强制重新生成全部测试文件并重启服务
python3 scripts/deploy_transfer_env.py deploy --force-restart
```

## 2. 远端目录结构与端口

| 路径 / 端口 | 内容 |
|---|---|
| `files/` | 测试数据 + `manifest.json`（每个文件的相对路径、字节数、md5） |
| `servers/` | `gen_files.py`（文件生成器）、`ftp_server.py`（FTP服务端封装） |
| `.venv/` | pyftpdlib 的隔离虚拟环境（系统 python 无 pip 时自动创建；失败则优雅跳过 FTP，不影响 HTTP/SFTP） |
| `pid/` `logs/` | 各服务进程号与日志（`ftp.log` / `http.log`） |
| **2121** | FTP（pyftpdlib，账号 `test`/`test`，根目录即 `files/`，可读写以支持上传方向测试） |
| **8081** | HTTP（`python3 -m http.server --directory files/`，纯静态+Range 支持） |
| （sshd 22） | SFTP —— 复用系统 sshd，无需额外进程；URI 形如 `sftp://zym@host<BASE>/files/x.bin` |

## 3. 测试文件集设计（为什么是这些尺寸）

生成器使用固定种子（默认 `--seed 20261215`），**内容确定、可复现**；manifest 的 md5 以磁盘事实为准。

| 文件 | 大小类 | 触发的代码路径 |
|---|---|---|
| `rand_1.bin` | 极小 | 边界：空/微文件读写 |
| `rand_8192.bin` | <10MiB | **完整内容 MD5** 校验路径（fileSizeLimit 之下）；也是续传头部探测窗口(8KB)的临界样本 |
| `rand_<N>.bin`（如 9M / 64M） | 任意追加尺寸 | 大文件传输主体、性能基线载体 |
| `twin_a_*.bin` + `twin_b_*.bin` | **fileSizeLimit+8KiB**，两文件**头尾各2KB完全相同、中段不同** | >10MiB 的"掐头去尾MD5"语义：正常应校验相等而实际内容不同——用于演示/回归该已知限制（README主文档 §4），以及验证按 md5 跳过逻辑不会被此对骗过传输正确性 |

追加自定义尺寸直接 `--size`，生成器自动命名 `rand_<bytes>.bin`。

## 4. smoke 测试流程（自动化部分做什么）

1. `cat files/manifest.json` 拉取清单；
2. 用仓库当前代码构建本地客户端到 `$TMPDIR/transfer_smoke_client`（可用 `--client` 指定已有二进制）；
3. 对每个协议（sftp / ftp / http），按尺寸类各选一个文件执行 `-i <URI> -o <临时目录>` 拉取；
4. **校验**：下载产物的 md5 == manifest 中的 md5，且退出码为 0；
5. 输出矩阵表：协议 × 文件 × 字节数 × 耗时 × MB/s × PASS/FAIL；任一失败整体退出码非零。

注意：smoke 走的是"目标不存在→全新下载"路径（v0.2.3 起跳过校验探测的最快路径）；
断点续传 / 脏文件重写等场景由 Go 单测覆盖（`client/*_test.go`），如需 CLI 级复现见 §6。

## 5. 人工核验清单（建议按序执行）

```bash
# ① 服务端存活与文件完整性
ssh zym@10.126.126.5 'ls -lR /mnt/data1/zhang/transfer_test/files | head -30'
python3 scripts/deploy_transfer_env.py status        # 期望 ftp/http: RUNNING

# ② HTTP 直连可用性（浏览器/curl 均可）
curl -sI http://10.126.126.5:8081/manifest.json | head -3      # 期望 200
curl -s http://10.126.126.5:8081/rand_8192.bin | md5sum        # 与 manifest.json 中该文件的 md5 一致

# ③ FTP 直连（任意 ftp client）
curl -s --list-only "ftp://test:test@10.126.126.5:2121/" | head
curl -s "ftp://test:test@10.126.126.5:2121/rand_8192.bin" | md5sum   # 同上应一致

# ④ SFTP（复用你的 ssh 登录）
ssh zym@10.126.126.5 'md5sum /mnt/data1/zhang/transfer_test/files/rand_8192.bin'  # 应与 manifest 一致

# ⑤ 三协议端到端 + md5 校验（一键）
python3 scripts/deploy_transfer_env.py smoke          # 期望底部 "smoke verdict: ALL PASS"

# ⑥ 服务端日志无异常
ssh zym@10.126.126.5 'tail -5 /mnt/data1/zhang/transfer_test/logs/*.log'
```

## 6. CLI 级场景复现（断点续传等，在任意有客户端的机器上）

```bash
B=/mnt/data1/zhang/transfer_test   # sftp 侧路径；http/ftp 用对应 URI 前缀
# 制造"真残片"后续传：先写入源文件前4KB到目标同名文件，再执行传输
ssh zym@10.126.126.5 "head -c 4096 $B/files/rand_8192.bin > /tmp/frag.bin"
./transfer -i sftp://zym@10.126.126.5$B/files/rand_8192.bin -o /tmp/frag_dir   # 同名目录映射
# 完成后比对：md5sum 与 manifest 一致；日志应出现 "resume ... (head-verified)"

# 同尺寸脏文件重写：目标预置等长异内容后重传，日志应出现 "... rewriting from scratch"
```

## 7. 已知限制 / 故障排查

- **FTP 缺失**：系统 python3 无 pip 且 venv+pip 装不上 pyftpdlib（离线机等）→ deploy 会打印
  `pyftpdlib: MISSING` 并跳过 FTP，HTTP/SFTP 不受影响；手动修复：在有网机器上
  `python3 -m venv .venv && .venv/bin/pip install pyftpdlib` 后重跑 deploy。
- **远端 shell**：所有远程命令通过 `bash -s` + stdin 执行，不依赖登录 shell（已兼容 zsh nomatch 等怪癖）。
- **端口冲突**：2121/8081 被占用时 startftp/starthttp 会静默失败——查 `logs/*.log`；改端口需编辑脚本顶部常量。
- **幂等语义**：已存在的测试文件默认复用（manifest 按磁盘重算 md5）；只有 `--force-restart` 才重新生成并重启服务。
