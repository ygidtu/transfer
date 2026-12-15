package client

import (
	"os"
	"path/filepath"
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
