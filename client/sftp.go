package client

import (
	"crypto/md5"
	"errors"
	"fmt"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	px "golang.org/x/net/proxy"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// SftpClient 连接的配置
type SftpClient struct {
	Host       *Proxy       // ssh的host，ssh://user:password@host:port/path
	Proxy      *Proxy       // ssh支持的socks或者ssh代理
	sshClient  *ssh.Client  //ssh client
	sftpClient *sftp.Client //sftp client
	reconnMu   sync.Mutex   // 会话重建串行化（并发worker共享连接时的断线自愈）
	SCP        bool         // 是否通过scp模式传输文件，scp模式不可单文件续传
	rsa        string       // rsa秘钥文件
	Concurrent int          // 传输的线程数

	// 可注入缝（测试用；生产路径为nil时走openAt/ensureReconnected真实实现）：
	openFileFn  func(path string, offset int64) (io.ReadCloser, error)
	reconnectFn func() error
}

/*
ensureReconnected SSH会话级重拨：retryReader的文件级Open失败（典型为整条TCP/SSH已死）时调用。
重建ssh+sftp客户端并重启keepalive；旧连接的keepalive goroutine会在下一次探测失败后自行退出。

并发安全：多worker共享连接时，重建在reconnMu下串行；拿到锁后先用一次轻量探活判断是否已被
其他goroutine重建（避免重复dial）。sftpClient与sshClient必须成对使用，任何一侧缺失都触发完整重建。

失败语义：重拨失败返回错误，由retryReader的退避/放弃逻辑接管（不在这里死循环）。
*/
func (cliConf *SftpClient) ensureReconnected() error {
	cliConf.reconnMu.Lock()
	defer cliConf.reconnMu.Unlock()

	if cliConf.sshClient != nil && cliConf.sftpClient != nil {
		if _, _, err := cliConf.sshClient.SendRequest("keepalive@openssh.com", true, nil); err == nil {
			return nil // 已被其他worker重建，直接复用
		}
	}

	log.Infof("sftp session dead; re-dialling %s ...", cliConf.Host.Addr())
	if err := cliConf.connect(); err != nil { // connect()会重建sshClient/sftpClient并重启keepalive
		return fmt.Errorf("session reconnect failed: %w", err)
	}
	log.Infof("sftp session restored")
	return nil
}

/*
NewSftp 新建新的Sftp传输客户端
@host: ssh host
@proxy: ssh所需的proxy，支持ssh或者socks5代理
@rsa: 认证key地址
@scp: 是否采用scp模式传输
@concurrent: 并行熟练
*/
func NewSftp(host, proxy *Proxy, rsa string, scp bool, concurrent int) *SftpClient {
	if host.Port == "" {
		host.Port = "22"
	}

	client := &SftpClient{Host: host, Proxy: proxy, SCP: scp, Concurrent: concurrent, rsa: rsa} // proxy必须装配进字段——旧版传入后被静默丢弃(字段恒nil)，connect()永远走直连分支，-x/--proxy从未生效（2026-12-15修复）
	if proxy != nil && proxy.Scheme != "ssh" && proxy.Scheme != "socks5" {
		log.Fatalf("sftp do not support %s proxy", proxy.Scheme)
	}

	return client // 纯构造不自连；连接统一由clientFromProxy单一入口执行。旧版在此自连后调用点又再连一次——慢链路上白付两次握手且失败概率翻倍（2026-12-15修复）
}

/*
defaultIdentityPath 解析默认私钥路径：显式指定的--rsa优先；否则取用户主目录下的.ssh/id_rsa。

必须经os.UserHomeDir()而不是直读HOME环境变量——Windows惯例上没有HOME（对应用户目录是
%USERPROFILE%，HOMEDRIVE+HOMEPATH为后备），旧实现 os.Getenv("HOME") 在Windows上得到空串，
拼出相对路径".ssh/id_rsa"：公钥认证静默失效、只有密码可用（远端调试实锤的系统特异性缺陷）。
os.UserHomeDir平台正确且与代码库其他位置一致（aws.go/hostconf.expandHome早已用它）。

home无法解析时返回空串——调用方跳过默认密钥探测，让认证阶段给出明确错误而非读相对路径垃圾。
*/
func defaultIdentityPath(rsa string) string {
	if rsa != "" {
		return rsa
	}
	home, err := os.UserHomeDir() // Unix→$HOME；Windows→%USERPROFILE%（后备HOMEDRIVE+HOMEPATH）
	if err != nil || home == "" {
		log.Debugf("cannot resolve user home directory; skipping default identity path")
		return ""
	}
	return filepath.Join(home, ".ssh", "id_rsa")
}

/*
sshConfig 完成ssh认证和登录
@username: 用户名
@password: 密码
@rsa: 认证秘钥的地址
*/
func sshConfig(username, password, rsa string) (*ssh.ClientConfig, error) {
	idRsa := defaultIdentityPath(rsa)
	var methods []ssh.AuthMethod

	if password != "" {
		log.Debugf("Auth through password")
		methods = append(methods, ssh.Password(password))
	} else if idRsa != "" {
		if _, err := os.Stat(idRsa); !os.IsNotExist(err) {
			log.Debugf("Auth through public key")
			r, err := os.Open(idRsa)
			if err != nil {
				return nil, fmt.Errorf("failed to open rsa file: %v", err)
			}
			key, err := io.ReadAll(r)
			if err != nil {
				return nil, fmt.Errorf("unable to read private key: %v", err)
			}

			// Create the Signer for this private key.
			signer, err := ssh.ParsePrivateKey(key)
			if err != nil {
				return nil, fmt.Errorf("unable to parse private key: %v", err)
			}

			// Use the PublicKeys method for remote authentication.
			methods = append(methods, ssh.PublicKeys(signer))
		}
	}

	return &ssh.ClientConfig{
		User:            username,
		Auth:            methods,
		Timeout:         60 * time.Second,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	}, nil
}

/*
keepAliveTarget 探测循环依赖的最小接口（*ssh.Client天然满足；测试注入假实现验证连败拆链语义）。
*/
type keepAliveTarget interface {
	SendRequest(name string, wantReply bool, payload []byte) (bool, []byte, error)
	Close() error
}

/*
runKeepAlive OpenSSH ServerAlive* 语义的执行体：

	探测成功 → 失败计数清零；失败 → 计数+1，达到 countMax 即网络层Close该连接。

拆链（而非仅退出goroutine）是判死后的正确动作：本地Close不等待任何网络往返，
死传输上滞留的请求随之快速失败——读流落入retryReader→ensureReconnected的既有自愈轨道，
写流快速报错计入本轮失败由账本续传兜底。这把"半开黑洞"的暴露时间从OS重传超时（分钟级）
压到 interval×countMax（默认45s）。间隔与次数来自per-host配置（Proxy.ServerAlive*，
-1走内置默认15s/3；Interval=0则调用方根本不会启动本循环）。
*/
func runKeepAlive(c keepAliveTarget, interval time.Duration, countMax int) {
	if countMax < 1 {
		countMax = 1
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	fails := 0
	for range ticker.C {
		if _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); err != nil {
			fails++
			log.Debugf("ssh keepalive probe failed (%d/%d): %v", fails, countMax, err)
			if fails >= countMax {
				log.Warnf("ssh keepalive: %d consecutive failures; closing dead transport", fails)
				_ = c.Close()
				return
			}
			continue
		}
		fails = 0
	}
}

/*
resolveKeepAlive 把端点配置（-1哨兵=未设置）解析为运行参数；第二个返回值为false表示显式关闭探测。
默认立场保持既有实战值：15s间隔、连败3次拆链（CountMax对齐OpenSSH上游默认）。
*/
func resolveKeepAlive(p *Proxy) (time.Duration, int, bool) {
	intervalSec, countMax := 15, 3
	if p != nil {
		if p.ServerAliveInterval >= 0 {
			intervalSec = p.ServerAliveInterval
		}
		if p.ServerAliveCountMax >= 0 {
			countMax = p.ServerAliveCountMax
		}
	}
	if intervalSec == 0 {
		return 0, 0, false // 显式关闭
	}
	return time.Duration(intervalSec) * time.Second, countMax, true
}

/*
startKeepAlive x/crypto的ssh包没有内置keepalive（ClientConfig也不提供该选项），
用OpenSSH风格探测请求维持链路活跃，防NAT/防火墙在慢速大文件传输的空闲窗口断连。
间隔/判死次数按端点配置（ServerAliveInterval/ServerAliveCountMax，默认15s/3；Interval=0显式关闭）。
探测连败达到上限会主动拆掉死传输（见runKeepAlive），读侧恢复由retryReader/ensureReconnected接手；
写侧则快速失败交由账本下轮续传。
*/
func (cliConf *SftpClient) startKeepAlive() {
	interval, countMax, on := resolveKeepAlive(cliConf.Host)
	if !on {
		return // ServerAliveInterval 0：显式关闭，不起探测
	}
	c := cliConf.sshClient // spawn时绑定当前连接；重连会为新链路另生实例，旧实例连败后自拆自退——避免"跟着字段漂移到新客户端而永不死亡"的保活增殖
	if c == nil {
		return
	}
	go runKeepAlive(c, interval, countMax)
}

// sshClient generate ssh client by id_rsa or password
func sshClient(host *Proxy, rsa string) (*ssh.Client, error) {

	config, err := sshConfig(host.Username, host.Password, rsa)
	if err != nil {
		return nil, err
	}
	// connect to ssh
	conn, err := ssh.Dial("tcp", host.Addr(), config)
	if err != nil {
		return nil, fmt.Errorf("failed to dial: %s", err)
	}
	return conn, nil
}

// sshClientConn generate a ssh client connection
func sshClientConn(conn net.Conn, host *Proxy, rsa string) (*ssh.Client, error) {
	config, err := sshConfig(host.Username, host.Password, rsa)
	if err != nil {
		return nil, err
	}

	c, channels, reqs, err := ssh.NewClientConn(conn, fmt.Sprintf("%s:%v", host.Host, host.Port), config)
	if err != nil {
		return nil, err
	}

	return ssh.NewClient(c, channels, reqs), nil
}

// clientType 返回客户端类型
func (_ *SftpClient) clientType() TransferClientType {
	return Sftp
}

// connect 连接至ssh服务器
func (cliConf *SftpClient) connect() error {

	// 断线后重建连接时先在网络层掐掉旧会话：本地Close不等待任何网络往返，死传输上滞留的sftp请求会随通道关闭而快速失败。
	// 刻意不调用sftp层的优雅close——黑洞期发SSH_FXP_CLOSE要等一个永远不会来的应答，会在重连路径自身引入新的挂起点。
	if cliConf.sshClient != nil {
		_ = cliConf.sshClient.Close()
	}

	if cliConf.Proxy == nil {
		client, err := sshClient(cliConf.Host, cliConf.rsa)

		if err != nil {
			return err
		}
		cliConf.sshClient = client
	} else if cliConf.Proxy.Scheme == "ssh" { // ssh proxy
		// dial to proxy server
		log.Infof("dail through ssh proxy: %s", cliConf.Proxy.Addr())
		proxyClient, err := sshClient(cliConf.Proxy, cliConf.rsa)

		if err != nil {
			return err
		}

		// generate connection through proxy server
		conn, err := proxyClient.Dial("tcp", cliConf.Host.Addr())

		if err != nil {
			return err
		}

		client, err := sshClientConn(conn, cliConf.Host, cliConf.rsa)
		if err != nil {
			return err
		}

		cliConf.sshClient = client
	} else if cliConf.Proxy.Scheme == "socks5" {
		log.Infof("dail through socks5 proxy: %s", cliConf.Proxy.Addr())
		dialer, err := px.SOCKS5("tcp", cliConf.Proxy.Addr(), nil, px.Direct)
		if err != nil {
			return err
		}

		conn, err := dialer.Dial("tcp", cliConf.Host.Addr())
		if err != nil {
			return err
		}

		client, err := sshClientConn(conn, cliConf.Host, cliConf.rsa)
		if err != nil {
			return err
		}

		cliConf.sshClient = client
	}

	// 修复：旧实现无条件先建一个普通sftp客户端，SCP分支再建并发版并丢弃前者——
	// pkg/sftp每次NewClient都会在SSH连接上开一个新的session channel，被丢弃的那个从不Close，
	// 即--scp模式下每次connect/重连泄漏一个会话。现在按模式只构造一次。
	var client *sftp.Client
	var err error
	if cliConf.SCP {
		log.Infof("Running on SCP mode")
		client, err = sftp.NewClient(cliConf.sshClient, sftp.UseConcurrentWrites(true), sftp.UseConcurrentReads(true))
	} else {
		client, err = sftp.NewClient(cliConf.sshClient)
	}
	if err != nil {
		return fmt.Errorf("failed to create client: %s", err)
	}

	cliConf.sftpClient = client
	cliConf.startKeepAlive() // 三条拨号路径共用：为当前链路spawn绑定它的keepalive实例；旧实例探测失败后自退（见startKeepAlive）

	log.Infof("connected to %s", cliConf.Host.Addr()) // 随"单一入口连接"改造自NewSftp移入；会话自愈重建时与ensureReconnected的restored日志并存，皆信息性、无害
	return err
}

// close closes the sftp connection
func (cliConf *SftpClient) close() error {
	if err := cliConf.sftpClient.Close(); err != nil {
		return err
	}
	return cliConf.sshClient.Close()
}

// exists check whether file or directory exists
func (cliConf *SftpClient) exists(path string) bool {
	_, err := cliConf.sftpClient.Lstat(path)
	return !os.IsNotExist(err)
}

// newFile create a new file on remote server
func (cliConf *SftpClient) newFile(path string) (*File, error) {

	if _, err := cliConf.sftpClient.Lstat(filepath.Dir(path)); os.IsNotExist(err) {
		err = cliConf.sftpClient.MkdirAll(filepath.Dir(path))
		if err != nil {
			return nil, err
		}
	}

	// 目标文件可能不存在（首次推送的场景），Lstat 失败时返回零值 File，避免空指针解引用
	stat, err := cliConf.sftpClient.Lstat(path)
	if err != nil {
		return &File{Path: path, Size: 0, IsFile: true, client: cliConf}, nil
	}
	return &File{Path: path, Size: stat.Size(), ModUnix: stat.ModTime().Unix(), IsFile: !stat.IsDir(), client: cliConf}, nil
}

// mkdir as name says
func (cliConf *SftpClient) mkdir(path string) error {
	if !cliConf.exists(path) {
		return cliConf.sftpClient.MkdirAll(path)
	}
	return nil
}

// mkParent make parent directory of path
func (cliConf *SftpClient) mkParent(path string) error {
	parent := filepath.Dir(path)
	if !cliConf.exists(parent) {
		return cliConf.mkdir(parent)
	}
	return nil
}

/*
reader 提供sftp服务器上特定文件的reader（带网络波动自愈能力，见retryReader）
@path: 文件路径
@offset: 文件的特定位置开始读取
*/
func (cliConf *SftpClient) reader(path string, offset int64) (io.ReadCloser, error) {
	open := cliConf.openFileFn
	if open == nil {
		open = cliConf.openAt
	}
	r, err := open(path, offset)
	if err != nil {
		return r, err
	}
	base := offset
	return &retryReader{
		cur: r,
		open: func(consumed int64) (io.ReadCloser, error) {
			r2, err2 := open(path, base+consumed)
			if err2 != nil {
				// 文件级Open失败通常意味着整条SSH已死：先做会话级重拨再重试一次；
				// 仍失败则把错误交回retryReader的退避/放弃逻辑。
				redial := cliConf.reconnectFn
				if redial == nil {
					redial = cliConf.ensureReconnected
				}
				if rerr := redial(); rerr != nil {
					log.Warnf("session reconnect attempt failed (%v)", rerr)
				} else {
					r2, err2 = open(path, base+consumed)
				}
			}
			return r2, err2
		},
		backoff: defaultRetryBackoff,
	}, nil
}

// openAt 打开远端文件并定位到offset（原reader逻辑，供retryReader重连复用）
func (cliConf *SftpClient) openAt(path string, offset int64) (io.ReadCloser, error) {
	r, err := cliConf.sftpClient.Open(path)
	if err != nil {
		return r, err
	}
	_, err = r.Seek(offset, 0)
	return r, err
}

/*
retryReader 为远端读流提供"断线自动重连+断点续传"：网络波动导致读错误时，
重新打开文件并Seek回已消费偏移继续读取——对上层(io.Copy/progressbar)完全透明，
进度不回退、无需人工干预。连续失败超过上限才向上抛错（该文件计为失败，账本保留）。

仅在串行读场景安全使用（io.Copy单协程语义），当前所有调用点满足。
*/
type retryReader struct {
	cur        io.ReadCloser
	open       func(consumed int64) (io.ReadCloser, error) // 以"已消费字节数"重开定位到断点的reader
	consumed   int64
	done       bool // EOF后进入终态，重复Read不再触碰已关闭的底层reader
	failStreak int
	backoff    time.Duration // 首次重试等待时长，指数退避封顶sftpRetryBackoffCap
}

const (
	defaultRetryBackoff     = 1 * time.Second
	sftpRetryBackoffCap     = 30 * time.Second
	maxConsecutiveReadFails = 20 // ~数分钟级窗口后放弃，交由账本下轮续传
)

func (rr *retryReader) Read(p []byte) (int, error) {
	if rr.done {
		return 0, io.EOF
	}
	for {
		n, err := rr.cur.Read(p)
		if n > 0 {
			rr.consumed += int64(n)
			if err == nil {
				rr.failStreak = 0
				return n, nil
			}
			// 先交付已读到的数据；错误留到下一次Read触发重连（不丢字节）
			return n, nil
		}

		if errors.Is(err, io.EOF) {
			_ = rr.cur.Close()
			rr.done = true
			return 0, io.EOF // EOF是正常终点，永不重试
		}

		// 读失败或空读：退避后重连续传
		rr.failStreak++
		if err == nil {
			err = fmt.Errorf("empty read with no progress") // 防御io.Reader的(n=0,nil)罕见实现，避免死循环
		}
		if rr.failStreak > maxConsecutiveReadFails {
			_ = rr.cur.Close()
			return 0, fmt.Errorf("sftp read gave up after %d consecutive failures at offset %d: %w",
				maxConsecutiveReadFails, rr.consumed, err)
		}

		wait := rr.backoff << min(rr.failStreak-1, 5) // 指数退避封顶30s
		if wait > sftpRetryBackoffCap {
			wait = sftpRetryBackoffCap
		}
		log.Warnf("remote read interrupted at offset %d (%v); reconnecting in %s (attempt %d/%d)",
			rr.consumed, err, wait, rr.failStreak, maxConsecutiveReadFails)
		time.Sleep(wait)

		_ = rr.cur.Close()
		next, oerr := rr.open(rr.consumed)
		if oerr != nil {
			log.Warnf("reconnect failed (%v), will keep retrying", oerr)
			continue // 重连失败也计入failStreak，走上面的退避与放弃逻辑
		}
		rr.cur = next
		// failStreak保持单调递增：只有真正成功交付数据的Read才清零（见上方n>0分支）。
		// 若在此处回退，持续故障场景将永远触顶不了maxConsecutiveReadFails而无限循环。
	}
}

func (rr *retryReader) Close() error { return rr.cur.Close() }

/*
writeAt 向服务器上某个文件的特定位置写入数据
@reader: 源文件的reader
@path: 写入对象的地址
@trunc: 写入的模式为trunc还是append
*/
func (cliConf *SftpClient) writeAt(reader io.Reader, path string, trunc bool) error {
	writerCode := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if trunc {
		writerCode = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	}
	f, err := cliConf.sftpClient.OpenFile(path, writerCode)
	if err != nil {
		return err
	}
	defer f.Close()

	// 与本地目标同策略：统一大缓冲复制（读侧远端时可流水线化，写侧减少往返）
	return copyBuffered(f, reader)
}

/*
stat 获取服务器上特定文件信息
@path: 文件路径
*/
func (cliConf *SftpClient) stat(path string) (os.FileInfo, error) {
	return cliConf.sftpClient.Lstat(path)
}

/*
getMd5 获取服务器上小文件的完整md5和大文件的头尾md5
@file: 服务器上文件对象
*/
func (cliConf *SftpClient) getMd5(file *File) error {
	if ok := cliConf.exists(file.Path); !ok {
		return nil
	}

	stat, err := cliConf.stat(file.Path)
	if err != nil {
		return err
	}

	var data []byte
	if stat.Size() < fileSizeLimit {
		reader, err := cliConf.reader(file.Path, 0)
		if err != nil {
			return err
		}
		defer reader.Close()
		data, err = io.ReadAll(reader)
		if err != nil {
			return err
		}
	} else {
		// ReadFull确保头尾各读满capacity/2字节，避免网络短读导致校验随机失配
		data = make([]byte, capacity)

		head, err := cliConf.reader(file.Path, 0)
		if err != nil {
			return err
		}
		if _, err := io.ReadFull(head, data[:capacity/2]); err != nil {
			head.Close()
			return err
		}
		head.Close()

		tail, err := cliConf.reader(file.Path, stat.Size()-capacity/2)
		if err != nil {
			return err
		}
		defer tail.Close()
		if _, err := io.ReadFull(tail, data[capacity/2:]); err != nil {
			return err
		}
	}

	file.Md5 = fmt.Sprintf("%x", md5.Sum(data))
	return nil
}

func (cliConf *SftpClient) listFiles(file *File) (FileList, error) {
	files := FileList{Files: []*File{}}

	// 修复panic：旧写法只拦截IsNotExist，其余任何错误（权限/连接中断/超时）下stat为nil
	// 却继续调用 stat.IsDir() ——列目录途中网络抖动即崩溃。现在一律转为带上下文的错误返回。
	stat, err := cliConf.sftpClient.Stat(file.Path)
	if stat == nil && err == nil {
		err = os.ErrNotExist // Stat实现差异下的防御：无信息等同不可访问
	}
	if err != nil || stat == nil {
		return files, fmt.Errorf("%s not accessible: %w", file.Path, err)
	}

	if stat.IsDir() {
		w := cliConf.sftpClient.Walk(file.Path)
		for w.Step() {
			if w.Err() != nil {
				// 修复panic：旧写法warn后继续处理该条目，而失败条目的w.Stat()/w.Path()不可用。
				log.Warnf("walk entry skipped: %v", w.Err())
				continue
			}

			st := w.Stat()
			if st == nil { // 防御性兜底：Step无错但Stat缺失的极端实现差异
				continue
			}

			if opt.Skip && filepath.Base(w.Path()) != "." && strings.HasPrefix(filepath.Base(w.Path()), ".") {
				continue
			}

			if !st.IsDir() {
				files.Files = append(
					files.Files,
					&File{Path: w.Path(), Size: st.Size(), ModUnix: st.ModTime().Unix(), IsFile: true, client: cliConf},
				)
				files.Total += st.Size()
			}
		}
	} else {
		files.Files = append(
			files.Files,
			&File{Path: file.Path, Size: stat.Size(), ModUnix: stat.ModTime().Unix(), IsFile: true, client: cliConf},
		)
		files.Total += stat.Size()
	}
	return files, nil
}
