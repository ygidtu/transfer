package client

/*
keepalive配置化与连败拆链语义的回归（ServerAliveInterval/ServerAliveCountMax）：

- resolveKeepAlive：哨兵(-1)→内置默认15s/3；Interval=0→显式关闭；显式值原样生效；
- runKeepAlive：连败达到CountMax必须Close（拆掉死传输）；成功必须清零计数；
- 配置解析：严格模式非法值致命、宽容模式告警跳过；applyHostDefaults只填空缺；
- 接线：非默认参数与显式关闭在真实进程内SSH/SFTP fixture下均不影响健康连接可用性。
  （拆链的"死链"场景由fake target在单元层精确锁定——x/crypto的SendRequest对纯黑洞无
  超时，进程内难以构造可判死的静默链路，这是既有的roadmap限制，不在本用例强行模拟。）
*/

import (
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeKeepAlive struct {
	mu       sync.Mutex
	failNext bool
	closed   bool
	probes   int
}

func (f *fakeKeepAlive) SendRequest(string, bool, []byte) (bool, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probes++
	if f.failNext {
		return false, nil, errors.New("simulated transport death")
	}
	return true, nil, nil
}

func (f *fakeKeepAlive) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeKeepAlive) setFail(v bool)  { f.mu.Lock(); f.failNext = v; f.mu.Unlock() }
func (f *fakeKeepAlive) wasClosed() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.closed }
func (f *fakeKeepAlive) probeCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.probes }

func TestResolveKeepAliveDefaultsAndDisable(t *testing.T) {
	setupFixturesLog(t)

	// 未配置（哨兵-1）→ 内置默认15s/3
	d, n, on := resolveKeepAlive(&Proxy{ServerAliveInterval: -1, ServerAliveCountMax: -1})
	if !on || d != 15*time.Second || n != 3 {
		t.Fatalf("defaults wrong: %v/%d/on=%v", d, n, on)
	}
	// 显式0 → 关闭
	if _, _, on = resolveKeepAlive(&Proxy{ServerAliveInterval: 0}); on {
		t.Fatal("ServerAliveInterval 0 must disable probing")
	}
	// 显式值原样生效
	if d, n, on = resolveKeepAlive(&Proxy{ServerAliveInterval: 60, ServerAliveCountMax: 1}); !on || d != 60*time.Second || n != 1 {
		t.Fatalf("explicit values lost: %v/%d", d, n)
	}
	// nil端点也走默认
	if d, n, on = resolveKeepAlive(nil); !on || d != 15*time.Second || n != 3 {
		t.Fatalf("nil proxy defaults wrong: %v/%d/on=%v", d, n, on)
	}
}

func TestRunKeepAliveTeardownAndReset(t *testing.T) {
	setupFixturesLog(t)

	// 连败拆链：3次全败 → 必须Close
	f := &fakeKeepAlive{}
	f.setFail(true) // 阶段1：全程失败，驱动连败拆链
	go runKeepAlive(f, 5*time.Millisecond, 3)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !f.wasClosed() {
		time.Sleep(2 * time.Millisecond)
	}
	if !f.wasClosed() {
		t.Fatalf("transport must be closed after %d consecutive failures (probes=%d)", 3, f.probeCount())
	}

	// 成功清零：先连败2次（未达3）再持续成功——不得拆链；随后转全败，必须达到上限自拆退出
	g := &fakeKeepAlive{}
	done := make(chan struct{})
	const iv = 20 * time.Millisecond
	go func() { runKeepAlive(g, iv, 3); close(done) }()
	g.setFail(true)
	time.Sleep(iv + iv/2) // 恰好2个tick失败——必须停在countMax之下
	g.setFail(false)
	time.Sleep(6 * iv) // 持续成功→计数清零
	if g.wasClosed() {
		t.Fatalf("healthy connection must never be closed by keepalive (probes=%d)", g.probeCount())
	}
	g.setFail(true) // 转为持续失败：从0重新累计到3后应拆链退出
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("loop must exit via teardown once failures reach countMax")
	}
	if !g.wasClosed() {
		t.Fatal("teardown must Close the target")
	}
}

func TestKeepAliveConfigParsingAndFilling(t *testing.T) {
	setupFixturesLog(t)

	entries, err := parseHostConfig([]byte(`
Host kb1
    ServerAliveInterval   30
    ServerAliveCountMax   5

Host kb2
    ServerAliveInterval   0        # 显式关闭
`))
	if err != nil {
		t.Fatal(err)
	}
	if entries[0].ServerAliveInterval != "30" || entries[0].ServerAliveCountMax != "5" {
		t.Fatalf("values not captured: %+v", entries[0])
	}
	if entries[1].ServerAliveInterval != "0" {
		t.Fatalf("explicit 0 lost: %+v", entries[1])
	}

	p := &Proxy{Host: "kb1", Scheme: "ssh", ServerAliveInterval: -1, ServerAliveCountMax: -1}
	applyHostDefaults(p, entries)
	if p.ServerAliveInterval != 30 || p.ServerAliveCountMax != 5 {
		t.Fatalf("filling failed: %+v", p)
	}
	// 只填空缺：已有显式值不得被覆盖
	p2 := &Proxy{Host: "kb1", Scheme: "ssh", ServerAliveInterval: 7, ServerAliveCountMax: 2}
	applyHostDefaults(p2, entries)
	if p2.ServerAliveInterval != 7 || p2.ServerAliveCountMax != 2 {
		t.Fatalf("explicit values overwritten: %+v", p2)
	}
	// 显式关闭经链路贯通（kb2 → 0 → 消费端关闭）
	p3 := &Proxy{Host: "kb2", Scheme: "ssh", ServerAliveInterval: -1, ServerAliveCountMax: -1}
	applyHostDefaults(p3, entries)
	if _, _, on := resolveKeepAlive(p3); on {
		t.Fatal("block's explicit 0 must disable probing end-to-end")
	}

	// 非法值：严格模式致命
	if _, err := parseHostConfig([]byte("Host x\n  ServerAliveInterval abc\n")); err == nil {
		t.Fatal("strict mode must reject non-integer keepalive value")
	}
	// 宽容模式（~/.ssh/config）：非法值告警跳过而非罢工，块内其余指令照常
	le, err := parseHostConfigLenient([]byte("Host x\n  ServerAliveInterval oops\n  User u\n"))
	if err != nil || len(le) != 1 || le[0].ServerAliveInterval != "" || le[0].User != "u" {
		t.Fatalf("lenient mode must skip bad value and keep the block: %+v (%v)", le, err)
	}
}

// 接线正确性：非默认参数（1s/2）与显式关闭（0）在真实进程内SSH/SFTP会话上都不影响
// 健康连接的正常使用——健康连接被keepalive误拆是最危险的回归形态，这里黑盒锁定。
func TestKeepAliveWiringOnRealTransport(t *testing.T) {
	setupFixturesLog(t)

	runCase := func(t *testing.T, intervalSec int) {
		fx := startSSHFixture(t)
		hostP, err := CreateProxy(sftpProxyURI(fx))
		if err != nil {
			t.Fatal(err)
		}
		hostP.ServerAliveInterval = intervalSec
		hostP.ServerAliveCountMax = 2

		cli := NewSftp(hostP, nil, "", false, 1)
		if err := cli.connect(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cli.close() }()

		time.Sleep(2500 * time.Millisecond) // 跨过一个以上探测周期（interval=1时）
		rc, err := cli.reader("data.bin", 0)
		if err != nil {
			t.Fatalf("interval=%ds: healthy connection must stay usable: %v", intervalSec, err)
		}
		rc.Close()
	}

	t.Run("aggressive-interval", func(t *testing.T) { runCase(t, 1) })
	t.Run("disabled", func(t *testing.T) { runCase(t, 0) })
}
