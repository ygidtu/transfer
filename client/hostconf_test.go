package client

import (
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseHostConfig(t *testing.T) {
	t.Setenv("FTP_PW", "s3cret!")
	t.Setenv("GENBOX_USER", "ops")

	data := []byte(`
# 整行注释；值内部的 # 不算注释（如 Password p#w）
Host backup-alias newsrv
    HostName   10.0.0.5
    Port       21
    User       ${GENBOX_USER}
    Password   ${FTP_PW}

Host web1
    hostname example.com      # 关键字大小写不敏感
    user     alice
    password p#w              # '#'保留在值内
`)
	entries, err := parseHostConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}

	first := entries[0]
	if len(first.Tokens) != 2 || first.Tokens[0] != "backup-alias" || first.Tokens[1] != "newsrv" {
		t.Fatalf("unexpected tokens: %v", first.Tokens)
	}
	if first.HostName != "10.0.0.5" || first.Port != "21" {
		t.Fatalf("unexpected entry fields: %+v", first)
	}
	if first.User != "ops" {
		t.Fatalf("${GENBOX_USER} not expanded: %q", first.User)
	}
	if first.Password != "s3cret!" {
		t.Fatalf("${FTP_PW} not expanded: hidden value")
	}

	second := entries[1]
	if second.HostName != "example.com" || second.User != "alice" || second.Password != "p#w" {
		t.Fatalf("case-insensitive keyword / inline-hash parsing failed: %+v", second)
	}
}

func TestParseHostConfigErrors(t *testing.T) {
	if _, err := parseHostConfig([]byte("User somebody\n")); err == nil {
		t.Fatal("directive before Host must fail")
	}
	if _, err := parseHostConfig([]byte("Host x\nFrobnicate yes\n")); err == nil {
		t.Fatal("unknown directive must fail with clear message")
	}
	if _, err := parseHostConfig([]byte("Host\n")); err == nil {
		t.Fatal("Host without token must fail")
	}
}

func TestExpandVarsFallback(t *testing.T) {
	os.Unsetenv("TRANSFER_TEST_ABSENT")
	got := expandVars("pre-${TRANSFER_TEST_ABSENT:-fallback}-post", false)
	if got != "pre-fallback-post" {
		t.Fatalf("default fallback failed: %q", got)
	}
	got = expandVars("${TRANSFER_TEST_ABSENT}", false)
	if got != "" {
		t.Fatalf("missing var without default must yield empty, got %q", got)
	}
}

// TestApplyHostDefaultsPriority 验证补全链：只填空不覆盖；别名替换仅限非IP主机。
func TestApplyHostDefaultsPriority(t *testing.T) {
	entries := []HostEntry{
		{Tokens: []string{"backup"}, HostName: "10.9.8.7", Port: "2121", User: "cfguser", Password: "cfgpass", IdentityFile: "/keys/id_cfg"},
	}

	t.Run("config fills empty fields and resolves alias to HostName", func(t *testing.T) {
		p := &Proxy{Host: "backup", Scheme: "ftp"}
		applyHostDefaults(p, entries)
		if p.Host != "10.9.8.7" || p.Port != "2121" || p.Username != "cfguser" ||
			p.Password != "cfgpass" || p.IdentityFile != "/keys/id_cfg" {
			t.Fatalf("unexpected resolution: %+v", *p)
		}
	})

	t.Run("URI explicit values win over config", func(t *testing.T) {
		p := &Proxy{Host: "backup", Port: "9900", Username: "uriuser", Password: "uripass", Scheme: "ftp"}
		applyHostDefaults(p, entries)
		if p.Port != "9900" || p.Username != "uriuser" || p.Password != "uripass" {
			t.Fatalf("URI values must not be overridden: %+v", *p)
		}
	})

	t.Run("IP-literal host is never rewritten to HostName", func(t *testing.T) {
		p := &Proxy{Host: "10.9.8.7", Scheme: "ftp"}
		applyHostDefaults(p, entries) // token是"backup"，与IP不匹配 → 整条不动
		if p.Host != "10.9.8.7" || p.Username != "" {
			t.Fatalf("non-matching host must stay untouched: %+v", *p)
		}
	})

	t.Run("first matching entry wins (ssh semantics)", func(t *testing.T) {
		dup := []HostEntry{
			{Tokens: []string{"backup"}, User: "first-entry"},
			{Tokens: []string{"backup", "other"}, User: "second-entry"},
		}
		p := &Proxy{Host: "backup"}
		applyHostDefaults(p, dup)
		if p.Username != "first-entry" {
			t.Fatalf("expected first match to win, got %q", p.Username)
		}
	})

	applyHostDefaults(nil, entries) // nil安全冒烟：不应panic
}

func TestApplyEnvDefaultsOnlyFills(t *testing.T) {
	t.Setenv(EnvUsername, "envuser")
	t.Setenv(EnvPassword, "envpass")

	p := &Proxy{Host: "h"}
	applyEnvDefaults(p)
	if p.Username != "envuser" || p.Password != "envpass" {
		t.Fatalf("env fallback failed: %+v", *p)
	}

	q := &Proxy{Host: "h", Username: "explicit", Password: ""}
	applyEnvDefaults(q)
	if q.Username != "explicit" {
		t.Fatal("explicit username must win over env")
	}
	if q.Password != "envpass" {
		t.Fatal("empty password should be filled from env")
	}
}

func TestCreateProxySpecialCharErrorGuidance(t *testing.T) {
	// 含空格的密码直接进URI必然解析失败，错误信息必须引导用户走config/env而不是无解报错
	_, err := CreateProxy("ftp://user:bad pass@host/x")
	if err == nil {
		t.Fatal("expected parse error for unencoded space in credentials")
	}
	msg := err.Error()
	if !strings.Contains(msg, "--config") || !strings.Contains(msg, EnvUsername) {
		t.Fatalf("error should guide to config/env indirection, got: %s", msg)
	}
}

func TestLoadHostConfigExplicitPathMissingIsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	if err := os.WriteFile(path, []byte("Host h\n User u\n"), os.ModePerm); err != nil {
		t.Fatal(err)
	}

	entries, err := loadHostConfig(path)
	if err != nil || len(entries) != 1 || entries[0].User != "u" {
		t.Fatalf("explicit config not loaded: %+v (%v)", entries, err)
	}

	_, err = loadHostConfig(filepath.Join(dir, "no-such-config"))
	if err == nil {
		t.Fatal("explicit but missing config must be an error (not silently ignored)")
	}
}

// Proxy指令解析：关键字大小写不敏感、${VAR}展开生效、值取到行尾（含空格）后去边距。
func TestParseHostConfigProxyDirective(t *testing.T) {
	t.Setenv("JUMP_PW", "jp@ss")
	t.Setenv("PROXY_PORT", "1080")

	data := []byte(`
Host srv1
    Proxy socks5://jumphost:${PROXY_PORT}   # 行内注释按" #"约定剥离
    hostname real.example.com

Host srv2
    PROXY ssh://jumpu:secret@jump.local     # 大写关键字等价
`)
	entries, err := parseHostConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}
	if want := "socks5://jumphost:1080"; entries[0].Proxy != want {
		t.Fatalf("entry0.Proxy = %q, want %q (变量展开+注释剥离)", entries[0].Proxy, want)
	}
	if want := "ssh://jumpu:secret@jump.local"; entries[1].Proxy != want {
		t.Fatalf("entry1.Proxy = %q, want %q", entries[1].Proxy, want)
	}
}

/*
代理优先级链（与凭证链同构）：端点Host块Proxy指令 > -x命令行 > $TRANSFER_PROXY；全无则直连。
跳板自身的凭证同样可来自另一个Host块/全局env（对-x的旧行为向后兼容）。错误消息不得回显URI内容。
*/
func TestPickEndpointProxyPriority(t *testing.T) {
	setupFixturesLog(t) // applyHostDefaults补全会写Debug日志

	endpoint := func(host string) *Proxy { return &Proxy{Host: host, Scheme: "sftp"} }

	entries, err := parseHostConfig([]byte(`
Host srv1
    Proxy socks5://blockhost:1080

Host jumphost
    User     jumpu
    Password ${JP}
`))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("endpoint block beats -x flag", func(t *testing.T) {
		p, err := pickEndpointProxy(endpoint("srv1"), entries, "http://flathost:3128")
		if err != nil || p == nil || p.Scheme != "socks5" || p.Host != "blockhost" {
			t.Fatalf("got %+v (%v); want socks5://blockhost from block", p, err)
		}
	})

	t.Run("-x used when no block proxy; jump creds filled from other block+env", func(t *testing.T) {
		t.Setenv("JP", "jp-secret") // ${VAR}在parseHostConfig时展开——env必须先就位，故子测试内自包含解析
		je, err := parseHostConfig([]byte("Host jumphost\n    User jumpu\n    Password ${JP}\n"))
		if err != nil {
			t.Fatal(err)
		}
		p, err := pickEndpointProxy(endpoint("other"), je, "ssh://jumphost")
		if err != nil || p == nil || p.Host != "jumphost" {
			t.Fatalf("got %+v (%v)", p, err)
		}
		if p.Username != "jumpu" || p.Password != "jp-secret" {
			t.Fatalf("jump creds not filled from config/env: user=%q pass-hidden-len=%d", p.Username, len(p.Password))
		}

		// ssh零配置语义回归：无任何来源时用户名兜底OS当前用户（原CreateProxy内默认，已后移）
		p2, err := pickEndpointProxy(endpoint("lonely-ssh"), nil, "ssh://somewhere")
		if err != nil || p2 == nil {
			t.Fatalf("got %+v (%v)", p2, err)
		}
		osUser, uerr := user.Current()
		if uerr != nil {
			t.Skipf("cannot resolve OS user: %v", uerr)
		}
		if p2.Username != osUser.Username {
			t.Fatalf("ssh default user = %q, want OS account %q", p2.Username, osUser.Username)
		}
	})

	t.Run("TRANSFER_PROXY env is the lowest-priority fallback", func(t *testing.T) {
		t.Setenv(EnvProxy, "socks5://envhost:${EP_PORT}")
		t.Setenv("EP_PORT", "9050")
		p, err := pickEndpointProxy(endpoint("anything"), nil, "") // 无config也无-x
		if err != nil || p == nil || p.Host != "envhost" || p.Port != "9050" {
			t.Fatalf("got %+v (%v); want env-derived socks proxy with expansion", p, err)
		}

		p2, err := pickEndpointProxy(endpoint("zzz-unmatched"), entries, "") // 有config但主机token不匹配 → 仍落到env兜底
		if err != nil || p2 == nil || p2.Host != "envhost" {
			t.Fatalf("got %+v (%v)", p2, err)
		}
	})

	t.Run("no source at all keeps direct semantics", func(t *testing.T) {
		p, err := pickEndpointProxy(endpoint("lonely"), nil, "")
		if err != nil || p != nil {
			t.Fatalf("got %+v (%v); want (nil,nil)", p, err)
		}
	})

	t.Run("malformed URIs error without echoing the value", func(t *testing.T) {
		bad := []byte("Host bad\n    Proxy ssh://u:s3cr3t@h:80x\n") // 非法端口触发Parse失败且URI内嵌密码
		be, err := parseHostConfig(bad)
		if err != nil {
			t.Fatal(err)
		}
		_, perr := pickEndpointProxy(endpoint("bad"), be, "")
		if perr == nil || strings.Contains(perr.Error(), "s3cr3t") {
			t.Fatalf("malformed block proxy: err=%v (must fail without leaking the URI)", perr)
		}

		t.Setenv(EnvProxy, "http://u:s3cr3t@h:80x")
		_, eerr := pickEndpointProxy(endpoint("fine"), nil, "")
		if eerr == nil || strings.Contains(eerr.Error(), "s3cr3t") {
			t.Fatalf("malformed TRANSFER_PROXY: err=%v (must fail without leaking)", eerr)
		}
	})
}

/*
OpenSSH ~/.ssh/config 兼容（宽容解析模式）回归：

该源是用户为OpenSSH书写的既有文件——未知指令跳过、结构问题降级、遇Match截断；
支持子集 Host/HostName/User/Port/IdentityFile，ProxyJump单跳映射为本工具Proxy指令。
同一份内容在严格模式下必须致命（transfer专用文件的typo保护不受本宽容度影响）。
*/
func TestParseSSHConfigLenientSubset(t *testing.T) {
	setupFixturesLog(t)

	data := []byte(`
# 真实世界样式的OpenSSH配置：大量与本工具无关的指令混在块里
Host ss bastion-ss
    HostName           192.0.2.77
    Port               2222
    User               ops
    IdentityFile       ~/.ssh/id_test
    ProxyJump          jump.example.com:443
    ControlMaster      auto
    ServerAliveInterval 30

Host chainbox
    ProxyJump a-hop,b-hop        # 多跳链：不支持，整条忽略（告警但不中断）
`)
	entries, err := parseHostConfigLenient(data)
	if err != nil {
		t.Fatalf("lenient parse must not fail on OpenSSH directives: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 blocks, got %+v", entries)
	}
	e := entries[0]
	if e.HostName != "192.0.2.77" || e.Port != "2222" || e.User != "ops" || e.IdentityFile == "" {
		t.Fatalf("basic directives not mapped: %+v", e)
	}
	if e.Proxy != "ssh://jump.example.com:443" {
		t.Fatalf("ProxyJump single-hop mapping wrong: %q", e.Proxy)
	}
	if entries[1].Proxy != "" {
		t.Fatalf("multi-hop ProxyJump must be ignored, got %q", entries[1].Proxy)
	}

	// 同一内容在严格模式必须报错（未知指令 ControlMaster 等）——两条轨道互不稀释。
	if _, serr := parseHostConfig(data); serr == nil {
		t.Fatal("strict mode must reject OpenSSH-only directives")
	}
}

// Match块出现即截断：其后的指令绝不能被错安到任何主机头上。
func TestParseSSHConfigLenientMatchTruncation(t *testing.T) {
	setupFixturesLog(t)

	data := []byte(`
Host first
    User alpha

Match user second
    HostName evil.example.com     # 条件配置：若继续解析会污染全局——必须停在Match之前
`)
	entries, err := parseHostConfigLenient(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].User != "alpha" || entries[0].HostName != "" {
		t.Fatalf("directives after Match must not apply anywhere: %+v", entries)
	}
}

// 查找链末位兜底：~/.ssh/config（lenient=true）；专用文件永远严格。
func TestImplicitCandidatesEndsWithOpenSSHConfig(t *testing.T) {
	if runtime.GOOS == "windows" { // UserHomeDir在Windows走USERPROFILE，HOME注入无效——CI的ubuntu覆盖该路径即可
		t.Skip("home override via HOME is a unix-semantics construct")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TRANSFER_CONFIG", "")

	cands := implicitHostConfigCandidates()
	if len(cands) == 0 {
		t.Fatal("no candidates?")
	}
	last := cands[len(cands)-1]
	wantPath := filepath.Join(home, ".ssh", "config")
	if last.path != wantPath || !last.lenient {
		t.Fatalf("last candidate = %+v, want {%s lenient}", last, wantPath)
	}
	for _, c := range cands[:len(cands)-1] {
		if c.lenient {
			t.Fatalf("only the OpenSSH fallback may be lenient: %+v", c)
		}
	}
}

// 端到端：只有 ~/.ssh/config 存在时，sftp://ss 形态的别名解析应当全链生效。
func TestLoadHostConfigFallsBackToOpenSSHFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("home override via HOME is a unix-semantics construct")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TRANSFER_CONFIG", "")

	cfgDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "Host ss\n    HostName 192.0.2.78\n    User ops\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	// 排除更高优先级候选的抢占（开发机上可能真存在专用配置）——存在则跳过而非误判。
	cwd, _ := os.Getwd()
	tmp, err := os.MkdirTemp("", "transfer-empty-cwd")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(cwd); _ = os.RemoveAll(tmp) }()

	if err := os.Chdir(tmp); err != nil { // cwd指向空目录：排除./transfer.conf与OS配置目录的抢占（链上更高优先级项）
		t.Fatal(err)
	}

	entries, lerr := loadHostConfig("")
	if lerr != nil {
		t.Fatalf("fallback must work, got %v", lerr)
	}
	var found bool
	for _, e := range entries {
		for _, tok := range e.Tokens {
			if tok == "ss" && e.HostName == "192.0.2.78" && e.User == "ops" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("OpenSSH fallback did not feed the resolver: %+v", entries)
	}
}
