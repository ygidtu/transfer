package client

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ygidtu/transfer/base"
	"go.uber.org/zap/zaptest"
)

// setupFixturesLog 给包级log注入测试logger。生产路径由InitClient赋值base.SugaredLog，
// 单测直接调用client内部函数时必须先具备它（新告警路径会用到）。
func setupFixturesLog(t *testing.T) {
	t.Helper()
	l := zaptest.NewLogger(t) // 该版本zaptest直接返回*zap.Logger，无error
	log = l.Sugar()
}

/*
A类回归：local.listFiles对Walk失败条目的防护。

旧实现在回调里先解引用info.Name()/info.IsDir()——filepath.Walk契约允许以
(info=nil,err!=nil)或携带err的重访调用回调，于是 --skip 下任何stat/ReadDir失败即panic；
不带--skip时该条目又被静默丢弃、目录同步不完整却无日志痕迹。修复后：告警+跳过，
其余条目照常枚举，整体不报错。（"部分失败是否应算整轮失败"属严格模式取舍，维持既有语义。）
*/
func TestLocalListFilesSurvivesWalkError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod-0 semantics require an unprivileged user")
	}
	setupFixturesLog(t)

	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	for p, c := range map[string]string{
		filepath.Join(root, "b.bin"):       "0123456789",
		filepath.Join(locked, "inner.txt"): "not-listable",
	} {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// LIFO：本清理先于t.TempDir的自动删除执行，权限恢复后目录才能被移除
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}

	for _, skip := range []bool{false, true} {
		opt = &base.Options{Skip: skip}
		got, err := (&LocalClient{}).listFiles(&File{Path: root})
		if err != nil {
			t.Fatalf("skip=%v: walk failure must degrade to warn+skip, got error %v", skip, err)
		}
		var names []string
		for _, f := range got.Files {
			names = append(names, filepath.Base(f.Path))
		}
		if len(got.Files) != 1 || !strings.Contains(strings.Join(names, ","), "b.bin") {
			t.Fatalf("skip=%v: expected exactly [b.bin] (unreadable subtree skipped), got %v", skip, names)
		}
	}
}

/*
B类回归：HTTP客户端模式的状态码语义。

旧newResp在Do之前检查恒为nil的req.Response（死代码），拿到resp后不看状态码——
404/5xx响应体被当正常数据：exists()对不存在路径恒真、getMd5把错误页文本存成md5、
reader()可能把错误流交给上层写出"成功"文件。修复后≥400一律转为带状态的error；
同时/list探测失败改走第三方静态源回退（该交互若无配套调整会被404直接打断列举）。
*/
func TestHTTPClientStatusHandling(t *testing.T) {
	setupFixturesLog(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/list": // 配套server的最小协议：?path=命中的文件报大小，其余404
			if r.URL.Query().Get("path") == "present.bin" {
				fmt.Fprint(w, "12345")
				return
			}
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "no such path")
		case "/md5":
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, "server exploded")
		case "/data/present.bin":
			fmt.Fprint(w, "hello-data")
		case "/data/missing.bin": // 模拟Range不可满足
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			fmt.Fprint(w, "unsatisfiable")
		case "/fallback.bin": // 第三方静态资源（HEAD/GET均可），供/list回退探测
			fmt.Fprint(w, "1234567")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	p, err := CreateProxy(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	hc := &HttpClient{host: p, root: &File{Path: "/", IsFile: false}} // server=false走客户端分支

	// exists：存在的为真，不存在必须为假（旧实现恒真）
	if !hc.exists("present.bin") {
		t.Fatal("exists(present.bin) = false, want true")
	}
	if hc.exists("absent.bin") {
		t.Fatal("exists(absent.bin) = true — regression: 404 must not count as existence")
	}

	// newFile：命中时报出服务端大小；未命中不报错、大小为0（既有语义不变）
	f, err := hc.newFile("present.bin")
	if err != nil || f.Size != 12345 {
		t.Fatalf("newFile(present) = (%+v,%v), want size 12345", f, err)
	}
	f2, err := hc.newFile("absent.bin")
	if err != nil || f2.Size != 0 {
		t.Fatalf("newFile(absent) = (%+v,%v), want zero-size no-error", f2, err)
	}

	// getMd5：服务端5xx必须变成error而不是把错误文本存进file.Md5
	target := &File{Path: "whatever"}
	if err := hc.getMd5(target); err == nil {
		t.Fatalf("getMd5 against 500 must fail; Md5 was set to %q", target.Md5)
	}

	// reader：4xx必须报错；正常数据可读
	if _, err := hc.reader("data/missing.bin", 1); err == nil {
		t.Fatal("reader must surface 416 instead of returning error body as data")
	}
	rc, err := hc.reader("data/present.bin", 0)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || string(body) != "hello-data" {
		t.Fatalf("reader happy path broken: %q %v", body, err)
	}

	// /list 404 → 必须落入第三方静态源回退（HEAD探测大小），而不是直接报错终止列举
	listed, err := hc.listFiles(&File{Path: "fallback.bin"})
	if err != nil {
		t.Fatalf("third-party fallback broken by status handling: %v", err)
	}
	if len(listed.Files) != 1 || listed.Total != 7 {
		t.Fatalf("fallback listing = %+v, want one file of size 7", listed)
	}
}
