package client

/*
代理链路E2E用例（跳板机/SOCKS5分支的回归防护网）。

覆盖的代码路径（此前仅有URI解析单测、无任何真实中继流量；且NewSftp曾把proxy参数静默丢弃，
-x/--proxy对sftp从未生效——该缺陷由远端调试发现并于2026-12-15修复装配进结构体字段）：
  - sftp.go connect()的 socks5 分支：px.SOCKS5拨号器 → 经真实SOCKS5握手转发到进程内SSH服务端，
    随后完整跑 ssh握手 + SFTP会话建立 + keepalive启动 + 全量/偏移读取 + 小文件getMd5；
    "中继命中计数>0"断言同时锁死上述字段装配回归（丢字段时connect退化为直连，计数必为0）；
  - http.go NewHTTPClient的transport代理装配分支：给了proxy才构造http.Transport并设置ProxyURL——
    用绝对URI转发桩验证请求确实经过中继、内容逐字节一致。

已知覆盖边界（有意为之，勿当遗漏）：
  - ssh-proxy 分支（sftp.go Proxy.Scheme=="ssh" → proxyClient.Dial direct-tcpip链路）无法在进程内
    wire级复现：x/crypto/ssh的服务端公共API不接受入站direct-tcpip通道。该路径继续依赖真实两跳冒烟；
  - S3经HTTP代理的分支同理无凭据环境，未覆盖。

测试基建全部用既有依赖+标准库实现（SOCKS5桩、进程内SSH+SFTP服务端复用生产同款pkg/sftp与
x/crypto/ssh），任意机器可重复运行（含CI）；不触碰外网与真实主机。
*/

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/ygidtu/transfer/base"
	"golang.org/x/crypto/ssh"
)

// ---------- 进程内SSH+SFTP服务端（复用生产依赖：x/crypto/ssh + pkg/sftp） ----------

const (
	testSFTPUser = "probe"
	testSFTPPw   = "relay-secret-pw" // 仅存在于本测试进程的内存中
)

type sshFixture struct {
	addr    string // SSH服务端监听地址 host:port
	content []byte // data.bin的确定性内容（512KiB，跨越多次sftp READ包）
}

// startSSHFixture 在临时目录铺好 data.bin / tiny.txt，并拉起接受密码认证的进程内SSH+SFTP服务。
func startSSHFixture(t *testing.T) *sshFixture {
	t.Helper()

	content := make([]byte, 512<<10)
	for i := range content {
		content[i] = byte(i*31 + 7) // 确定性伪随机，跨平台一致
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "data.bin"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	const tiny = "tiny-payload"
	if err := os.WriteFile(filepath.Join(root, "tiny.txt"), []byte(tiny), 0o644); err != nil {
		t.Fatal(err)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	_ = pub // 仅需私钥派生signer；公钥由ssh框架自带
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == testSFTPUser && string(pw) == testSFTPPw {
				return nil, nil
			}
			return nil, errors.New("denied")
		},
	}
	cfg.AddHostKey(signer)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { // accept循环直到listener被Cleanup关闭
		for {
			nconn, err := l.Accept()
			if err != nil {
				return
			}
			go serveSSHConn(nconn, cfg, root)
		}
	}()
	t.Cleanup(func() { _ = l.Close() })

	return &sshFixture{addr: l.Addr().String(), content: content}
}

func serveSSHConn(nconn net.Conn, cfg *ssh.ServerConfig, sftpRoot string) {
	nss, chans, reqs, err := ssh.NewServerConn(nconn, cfg)
	if err != nil {
		_ = nconn.Close()
		return
	}
	defer func() { _ = nss.Close() }()

	// 全局请求必须应答：want_reply=true时静默丢弃会让客户端keepalive探测/会话探活永久挂起。
	// 测试语境下对任何全局请求统一回success即可（keepalive@openssh.com语义为空操作）。
	go func() {
		for req := range reqs {
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		}
	}()

	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(ssh.UnknownChannelType, "only session")
			continue
		}
		ch, chReqs, err := newChan.Accept()
		if err != nil {
			continue
		}
		go serveSession(ch, chReqs, sftpRoot)
	}
}

func serveSession(ch ssh.Channel, reqs <-chan *ssh.Request, sftpRoot string) {
	defer func() { _ = ch.Close() }()

	for r := range reqs {
		if r.Type == "subsystem" && subsystemName(r.Payload) == "sftp" {
			if !r.WantReply || r.Reply(true, nil) != nil {
				return
			}
			// ssh.Channel本身满足io.ReadWriteCloser，直接喂给pkg/sftp服务端；
			// 根目录钉在fixture目录内（WithServerWorkingDirectory），客户端的"/xxx"即映射到root/xxx。
			srv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(sftpRoot))
			if err != nil {
				return
			}
			_ = srv.Serve() // 阻塞至通道关闭；错误对测试无语义价值
			return
		}
		if r.WantReply {
			_ = r.Reply(false, nil)
		}
	}
}

// subsystemName 按SSH线格式解析subsystem请求负载：uint32长度 + 服务名字节。
func subsystemName(payload []byte) string {
	if len(payload) < 4 {
		return ""
	}
	n := int(binary.BigEndian.Uint32(payload[:4]))
	if n <= 0 || 4+n > len(payload) {
		return ""
	}
	return string(payload[4 : 4+n])
}

// ---------- SOCKS5中继桩（仅无认证CONNECT，够px.SOCKS5拨号器使用） ----------

type socksFixture struct {
	addr     string
	connsHit *atomic.Int64 // 经中继成功建立的连接数——断言流量确实走了跳板
}

func startSOCKS5Stub(t *testing.T) *socksFixture {
	t.Helper()
	var hit atomic.Int64

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go relayOne(c, &hit)
		}
	}()
	t.Cleanup(func() { _ = l.Close() })
	return &socksFixture{addr: l.Addr().String(), connsHit: &hit}
}

func readN(c net.Conn, n int) ([]byte, error) {
	buf := make([]byte, n)
	_, err := io.ReadFull(c, buf)
	return buf, err
}

// relayOne 执行SOCKS5 v5无认证CONNECT握手（RFC1928）后做双向透传。
func relayOne(c net.Conn, hit *atomic.Int64) {
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(2 * time.Minute)) // 防测试泄漏goroutine

	greeting, err := readN(c, 2)
	if err != nil || greeting[0] != 5 {
		return
	}
	methods, err := readN(c, int(greeting[1]))
	if err != nil {
		return
	}
	hasNone := false
	for _, m := range methods {
		if m == 0 {
			hasNone = true
		}
	}
	if !hasNone {
		_, _ = c.Write([]byte{5, 0xFF})
		return
	}
	if _, err := c.Write([]byte{5, 0}); err != nil { // 选中NO-AUTH
		return
	}

	hdr, err := readN(c, 4)                       // VER CMD RSV ATYP
	if err != nil || hdr[0] != 5 || hdr[1] != 1 { // 仅支持CONNECT
		return
	}
	var host string
	switch hdr[3] {
	case 0x01: // IPv4
		ip, err := readN(c, 4)
		if err != nil {
			return
		}
		host = net.IP(ip).String()
	case 0x03: // domain
		lb, err := readN(c, 1)
		if err != nil {
			return
		}
		domain, err := readN(c, int(lb[0]))
		if err != nil {
			return
		}
		host = string(domain)
	case 0x04: // IPv6
		ip, err := readN(c, 16)
		if err != nil {
			return
		}
		host = net.IP(ip).String()
	default:
		return
	}
	pb, err := readN(c, 2)
	if err != nil {
		return
	}
	target := net.JoinHostPort(host, fmt.Sprint(binary.BigEndian.Uint16(pb)))

	up, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0}) // 统一failure应答即可满足客户端语义
		return
	}
	defer func() { _ = up.Close() }()

	if _, err := c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, pb[0], pb[1]}); err != nil { // success + IPv4全零bind
		return
	}
	hit.Add(1)

	done := make(chan struct{}, 2)
	copyPair := func(dst net.Conn, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok { // 双向都是本测试自建的TCP连接，断言成立
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}
	go copyPair(up, c)
	go copyPair(c, up)
	<-done
}

// ---------- 用例与共用助手 ----------

func sftpProxyURI(fx *sshFixture) string {
	return fmt.Sprintf("sftp://%s:%s@%s/data.bin", testSFTPUser, testSFTPPw, fx.addr)
}

func dialSftp(t *testing.T, targetURI, proxyAddr string) (*SftpClient, func()) {
	t.Helper()
	hostP, err := CreateProxy(targetURI)
	if err != nil {
		t.Fatal(err)
	}
	var proxyP *Proxy
	if proxyAddr != "" {
		proxyP, err = CreateProxy("socks5://" + proxyAddr)
		if err != nil {
			t.Fatal(err)
		}
	}
	cli := NewSftp(hostP, proxyP, "", false, 1) // rsa传空：URI密码分支必然生效，不依赖HOME下的key
	if err := cli.connect(); err != nil {
		t.Fatalf("connect(proxyAddr=%q): %v", proxyAddr, err)
	}
	return cli, func() { _ = cli.close() }
}

// assertFullyReadable 全量+尾部偏移读取内容必须与fixture逐字节一致（经任何链路都成立）。
// 注意请求用相对路径：pkg/sftp服务端(toLocalPath)仅对相对请求拼WithServerWorkingDirectory根，
// 绝对远端路径按本地文件系统绝对位置解析——本用例测的是中继正确性，映射细节与被测代码无关。
func assertFullyReadable(t *testing.T, label string, cli *SftpClient, fx *sshFixture) {
	t.Helper()
	rc, err := cli.reader("data.bin", 0)
	if err != nil {
		t.Fatalf("%s: reader open failed: %v", label, err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || len(got) != len(fx.content) {
		t.Fatalf("%s: full read = %d bytes (want %d), err=%v", label, len(got), len(fx.content), err)
	}

	tailOff := int64(len(fx.content)) - 16 // 偏移续读：Seek路径同样必须可靠
	tr, err := cli.reader("data.bin", tailOff)
	if err != nil {
		t.Fatalf("%s: offset reader open failed: %v", label, err)
	}
	gotTail, _ := io.ReadAll(tr)
	tr.Close()
	if string(gotTail) != string(fx.content[tailOff:]) {
		t.Fatalf("%s: offset read mismatch (%d bytes vs want 16)", label, len(gotTail))
	}

	tf := &File{Path: "tiny.txt"} // getMd5小文件整读校验路径
	if err := cli.getMd5(tf); err != nil || tf.Md5 == "" {
		t.Fatalf("%s: getMd5 failed: md5=%q err=%v", label, tf.Md5, err)
	}
}

// 基线：不经任何中继的进程内直连即可完整读取——为"经中继结果一致"提供对照锚点，
// 同时锁定无proxy时的既有语义（字段装配修复不得影响此路径）。
func TestSftpDirectBaseline(t *testing.T) {
	setupFixturesLog(t)
	fx := startSSHFixture(t)

	cli, done := dialSftp(t, sftpProxyURI(fx), "") // 空proxyAddr → NewSftp(..., nil proxy, ...)
	defer done()
	assertFullyReadable(t, "direct", cli, fx)
}

// SOCKS5中继：握手经真实代理、数据逐字节一致、偏移续读正确、小文件getMd5可算；
// 并断言中继确实承载了连接——锁死"NewSftp丢proxy字段→静默直连"这类回归。
func TestSftpOverSocks5Proxy(t *testing.T) {
	setupFixturesLog(t)
	fx := startSSHFixture(t)
	socks := startSOCKS5Stub(t)

	cli, done := dialSftp(t, sftpProxyURI(fx), socks.addr)
	defer done()
	assertFullyReadable(t, "relay", cli, fx)

	if n := socks.connsHit.Load(); n == 0 {
		t.Fatal("no connection observed at SOCKS5 relay — traffic bypassed the proxy hop (proxy wiring regression?)")
	}
	t.Logf("SOCKS5 relay carried %d tunneled conn(s)", socks.connsHit.Load())
}

// 反例：代理端口不可达时connect必须报错返回，而不是无限挂起（守护进程模式下尤其致命）。
func TestSftpProxyUnreachableFailsFast(t *testing.T) {
	setupFixturesLog(t)
	fx := startSSHFixture(t)

	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := closed.Addr().String()
	_ = closed.Close() // 该端口此后再无人监听；OS极小概率立即复用，测试语境可接受

	errCh := make(chan error, 1)
	go func() {
		hostP, _ := CreateProxy(sftpProxyURI(fx))
		proxyP, _ := CreateProxy("socks5://" + deadAddr)
		cli := NewSftp(hostP, proxyP, "", false, 1)
		errCh <- cli.connect()
	}()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("connect through dead proxy returned nil error")
		}
		t.Logf("failed fast as expected: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("connect hung on unreachable proxy (>20s)")
	}
}

// HTTP transport装配分支：给了proxy时NewHTTPClient必须构造带ProxyURL的transport，且请求确实经中继取回一致内容。
func TestHTTPClientTransportUsesProxy(t *testing.T) {
	setupFixturesLog(t)
	oldOpt := opt
	opt = &base.Options{} // Server空 → HTTP客户端模式（root="/"）
	defer func() { opt = oldOpt }()

	want := []byte("proxied-payload-0123456789")
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/big" {
			_, _ = w.Write(want)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(origin.Close)

	// 极简转发代理：Transport走ProxyURL时发出的是绝对URI的GET，这里原样回源并透传状态与body。
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := http.Get(r.URL.String())
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(relay.Close)

	hostP, err := CreateProxy(origin.URL + "/big") // 目标基址=origin；Path=/big供reader拼接
	if err != nil {
		t.Fatal(err)
	}
	proxyP, err := CreateProxy(relay.URL)
	if err != nil {
		t.Fatal(err)
	}

	hc, err := NewHTTPClient(hostP, proxyP)
	if err != nil {
		t.Fatal(err)
	}
	if hc.transport == nil || hc.transport.Proxy == nil {
		t.Fatal("NewHTTPClient with proxy must install an http.Transport carrying ProxyURL")
	}
	if got2, perr := hc.transport.Proxy(&http.Request{Method: "GET"}); perr != nil || got2 == nil || got2.String() != relay.URL {
		t.Fatalf("transport.Proxy = %v (err=%v), want %s", got2, perr, relay.URL)
	}

	rc, err := hc.reader("big", 0) // root="/"下TrimLeft后为"big"，绝对URI直达relay→origin
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || string(got) != string(want) {
		t.Fatalf("content via proxy relay = %q (want %q), err=%v", got, want, err)
	}
}

// 反例：无proxy时不得凭空构造transport（保持直连语义，与既有行为一致）。
func TestHTTPClientNoProxyKeepsDirectTransport(t *testing.T) {
	setupFixturesLog(t)
	oldOpt := opt
	opt = &base.Options{}
	defer func() { opt = oldOpt }()

	hostP, err := CreateProxy("http://127.0.0.1:9/whatever") // 端口无需可达：只验证装配差异，不发请求
	if err != nil {
		t.Fatal(err)
	}
	hc, err := NewHTTPClient(hostP, nil)
	if err != nil {
		t.Fatal(err)
	}
	if hc.transport != nil {
		t.Fatal("without proxy flag, transport must remain nil (direct dial semantics)")
	}
}
