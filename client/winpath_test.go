package client

import (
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
