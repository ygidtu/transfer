package client

/*
具名端点（配置注册表）回归：transfer -i alias:/path -o alias2 与裸别名形态。

覆盖：命令行形态判别（URI优先透传、冒号形态未知别名硬错误、裸token未命中回落本地、
单字母盘符护栏）、BasePath拼接与缺失路径报错、协议/凭证/keepalive透传、s3根归一；
以及一条全链路E2E：显式--config里的ssh别名 → 进程内SSH/SFTP fixture → 真实传输落盘比对。
*/

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ygidtu/transfer/base"
)

func aliasFixtures(t *testing.T) []HostEntry {
	t.Helper()
	entries, err := parseHostConfig([]byte(`
Host lab
    Protocol   ssh
    HostName   lab.example.org
    User       deploy
    IdentityFile ~/.ssh/id_lab
    BasePath   /data/dumps
    ServerAliveInterval 30

Host store
    Protocol   ftp
    HostName   files.example.net
    Port       2121
    User       svc
    Password   ${STORE_PW}
    BasePath   /srv/uploads

Host bucket
    Protocol   s3
    HostName   staging

Host rootless
    Protocol   ssh
    HostName   x.example
`))
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestResolveEndpointAliasForms(t *testing.T) {
	setupFixturesLog(t)
	t.Setenv("STORE_PW", "sp")
	entries := aliasFixtures(t)

	// URI输入绝不被别名层触碰
	if p, handled, err := resolveEndpointAlias("sftp://lab/x", entries); handled || err != nil || p != nil {
		t.Fatalf("URI must pass through: %+v %v %v", p, handled, err)
	}

	// 冒号形态 + 裸别名 解析 lab
	for _, in := range []string{"lab:/run21", "lab"} {
		p, handled, err := resolveEndpointAlias(in, entries)
		if !handled || err != nil || p == nil {
			t.Fatalf("%q: resolve failed (%v)", in, err)
		}
		wantPath := "/data/dumps"
		if in != "lab" {
			wantPath = "/data/dumps/run21"
		}
		if p.Scheme != "ssh" || p.Host != "lab.example.org" || p.Port != "22" || p.Path != wantPath {
			t.Fatalf("%q -> %+v, want ssh lab.example.org:22 %s", in, p, wantPath)
		}
		if p.Username != "deploy" || p.IdentityFile == "" || p.ServerAliveInterval != 30 {
			t.Fatalf("%q credential/keepalive passthrough broken: %+v", in, p)
		}
	}

	// 未知别名：冒号形态硬错误；裸token回落本地
	if _, _, err := resolveEndpointAlias("nope:/x", entries); err == nil || !strings.Contains(err.Error(), "unknown endpoint alias") {
		t.Fatalf("colon form with unknown alias must be fatal, got %v", err)
	}
	if p, handled, err := resolveEndpointAlias("nope", entries); handled || err != nil || p != nil {
		t.Fatalf("bare unknown token must fall back to local semantics: %+v %v %v", p, handled, err)
	}

	// 盘符护栏与本地路径护栏
	for _, in := range []string{"c:/Users/x", "D:/x", "./rel/dir", "a/b"} {
		if p, handled, err := resolveEndpointAlias(in, entries); handled || err != nil || p != nil {
			t.Fatalf("%q must not enter alias channel: %+v %v %v", in, p, handled, err)
		}
	}
	// 半吊子冒号形态给出指向性错误（而不是当本地文件名）
	if _, _, err := resolveEndpointAlias("lab:run21", entries); err == nil || !strings.Contains(err.Error(), "missing path after ':'") {
		t.Fatalf("'lab:run21' should hint alias form error, got %v", err)
	}

	// ftp端点：端口/凭证/拼接
	p, _, err := resolveEndpointAlias("store:/2026", entries)
	if err != nil || p.Scheme != "ftp" || p.Port != "2121" || p.Password != "sp" || p.Path != "/srv/uploads/2026" {
		t.Fatalf("store resolve wrong: %+v (%v)", p, err)
	}

	// s3：Host即profile、空BasePath归一为根
	p, _, err = resolveEndpointAlias("bucket", entries)
	if err != nil || p.Scheme != "s3" || p.Host != "staging" || p.Path != "/" {
		t.Fatalf("s3 alias wrong: %+v (%v)", p, err)
	}

	// 无BasePath的别名：裸形态明确报错，冒号形态可用
	if _, _, err := resolveEndpointAlias("rootless", entries); err == nil || !strings.Contains(err.Error(), "BasePath") {
		t.Fatalf("missing BasePath must error with guidance, got %v", err)
	}
	if p, _, err := resolveEndpointAlias("rootless:/tmp/x", entries); err != nil || p.Path != "/tmp/x" {
		t.Fatalf("rootless colon form failed: %+v %v", p, err)
	}
}

// 全链路：--config 里的ssh别名 → 进程内SSH/SFTP fixture → Start()真实传输落盘。
func TestNamedEndpointEndToEnd(t *testing.T) {
	setupFixturesLog(t)
	oldOpt, oldLog, oldBase := opt, log, base.SugaredLog
	base.SugaredLog = log // InitClient开头以base.SugaredLog覆写log——别名解析阶段就会写Info日志，测试必须提前立好
	defer func() { opt, log, base.SugaredLog = oldOpt, oldLog, oldBase }()

	fx := startSSHFixture(t)
	host, port, err := net.SplitHostPort(fx.addr)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	cfg := filepath.Join(dir, "transfer.conf")
	// BasePath用fixture的相对语义（服务端workdir根内），冒号形态则原样透传
	body := fmt.Sprintf(`
Host labbox
    Protocol ssh
    HostName %s
    Port     %s
    User     %s
    Password %s
    BasePath data.bin
`, host, port, testSFTPUser, testSFTPPw)
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	out := t.TempDir()
	tr, err := InitClient(&base.Options{Config: cfg, Source: "labbox", Target: out, Concurrent: 1})
	if err != nil {
		t.Fatalf("alias InitClient: %v", err)
	}
	tr.Start()

	got, err := os.ReadFile(filepath.Join(out, "data.bin"))
	if err != nil {
		t.Fatalf("output not written: %v", err)
	}
	if len(got) != len(fx.content) {
		t.Fatalf("size mismatch: %d vs %d", len(got), len(fx.content))
	}
}
