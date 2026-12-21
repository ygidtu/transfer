package client

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestLocalFileURIIfNeeded 验证裸路径→file URI的转换：POSIX输出与旧实现逐字节一致，
// Windows盘符走三斜杠路径形态（修复url.Parse invalid port崩溃）。远程URI必须原样透传。
func TestLocalFileURIIfNeeded(t *testing.T) {
	if runtime.GOOS != "windows" {
		got := localFileURIIfNeeded("/tmp/xfer data/a.txt") // 含空格也不应破坏结构
		want := "file://" + filepath.ToSlash(mustAbs(t, "/tmp/xfer data/a.txt"))
		if got != want {
			t.Fatalf("POSIX regression: got %q want %q", got, want)
		}
	}

	for _, uri := range []string{"ftp://h/d", "s3://profile/path", "http://1.2.3.4:8080/a"} {
		if localFileURIIfNeeded(uri) != uri {
			t.Fatalf("remote URI must pass through: %q", uri)
		}
	}

	if !isWindowsDrive("C:/Users/x") || isWindowsDrive("/tmp/x") || isWindowsDrive("c:x/y") {
		t.Fatal("drive-letter detection broken")
	}
}

// TestNormalizeWindowsDrivePath 直接测纯函数（不受运行平台GOOS门控影响）：
// "/C:/a/b" → "C:\a\b"，非盘符形态原样返回。
func TestNormalizeWindowsDrivePath(t *testing.T) {
	cases := []struct {
		in   string
		want func(string) string // 期望值按平台分隔符规则计算
	}{
		{"/C:/Users/a b/f.txt", func(s string) string { return filepath.FromSlash("C:/Users/a b/f.txt") }},
		{"/d:/x", func(s string) string { return filepath.FromSlash("d:/x") }},
		{"/tmp/x", func(string) string { return "/tmp/x" }}, // 非盘符形态原样返回（含POSIX路径）
		{"/", func(string) string { return "/" }},
	}

	for _, c := range cases {
		if got := windowsDriveToNative(c.in); got != c.want("") {
			t.Fatalf("windowsDriveToNative(%q) = %q, want %q", c.in, got, c.want(""))
		}
	}
}

func mustAbs(t *testing.T, p string) string {
	t.Helper()
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

/*
TestDefaultIdentityPath 默认私钥路径解析（sftp公钥认证的系统兼容性回归）：

旧实现 os.Getenv("HOME")+".ssh/id_rsa" 在Windows上得到空串拼出的相对路径——公钥认证静默失效。
修复后必须经os.UserHomeDir()（Unix→$HOME；Windows→%USERPROFILE%），且home不可解析时返回空串，
绝不产出".ssh/id_rsa"这类相对垃圾。本断言跨平台成立：happy path以当前环境实际UserHomeDir为基准。
*/
func TestDefaultIdentityPath(t *testing.T) {
	setupFixturesLog(t) // home失败分支会写Debug日志

	// 显式指定优先（--rsa/config IdentityFile链路一致性）
	if got := defaultIdentityPath("/custom/key.pem"); got != "/custom/key.pem" {
		t.Fatalf("explicit path not honored: %q", got)
	}

	// happy path：与os.UserHomeDir的当前结果逐字一致（平台差异由stdlib吸收）
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		want := filepath.Join(home, ".ssh", "id_rsa")
		if got := defaultIdentityPath(""); got != want {
			t.Fatalf("default path = %q, want %q", got, want)
		}
	}

	// home不可解析：必须返回空串而非相对路径（Unix语义下清空HOME即可构造；Windows跳过该分支）
	if runtime.GOOS == "windows" {
		return
	}
	t.Setenv("HOME", "") // os.UserHomeDir对空$HOME报错——模拟无法解析用户目录的环境
	if got := defaultIdentityPath(""); got != "" {
		t.Fatalf("unresolvable home must yield empty path, got %q (relative-path regression)", got)
	}
}
