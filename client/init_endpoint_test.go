package client

/*
InitClient端点契约回归（--server豁免target必填的配套修复，2026-12-15）：

main.go的CLI gate放宽后，库层保持同构规则作为第二道防线——传输模式空target显式报错；
server模式不需要target即可构造出服务侧Transfer。两条用例都只触碰本地文件系统与纯构造函数，
不绑定端口、不出网，任意环境可重复运行。
*/

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ygidtu/transfer/base"
)

// isolateHostConfigEnv 把host-config发现链的全部外部输入钉死为空：本文件用例只关心端点契约，
// 不能让开发机上真实存在的 transfer.conf / OS配置目录 / ~/.ssh/config（末位兜底候选）渗进来——
// HOME指向空临时目录即让UserHomeDir找不到任何ssh config。t.Setenv自动复原。
func isolateHostConfigEnv(t *testing.T) {
	t.Helper()
	t.Setenv("TRANSFER_CONFIG", "")
	if home := os.Getenv("HOME"); home != "" || runtime.GOOS != "windows" {
		t.Setenv("HOME", t.TempDir())
	}
}

// server模式：无target也能构造Transfer，且source被挂到HTTP服务客户端上（不启动监听）。
func TestInitClientServerModeNeedsNoTarget(t *testing.T) {
	isolateHostConfigEnv(t) // 隔离开发者环境的隐式config链（含~/.ssh/config兜底候选）

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	oldOpt, oldLog := opt, log // InitClient会改写包级opt/log（TestMain装的Noplogger也会被顶掉）——保存并在结束时归位，避免污染后续用例
	setupFixturesLog(t)        // 测试执行期间自身也要有可用logger
	defer func() { opt, log = oldOpt, oldLog }()

	tr, err := InitClient(&base.Options{
		Source: dir,
		Server: "http://127.0.0.1:0", // 端口占位；InitClient阶段不会ListenAndServe（那在Start里）
	})
	if err != nil {
		t.Fatalf("server mode without target must be accepted, got %v", err)
	}
	if tr == nil || tr.target != nil || tr.source == nil {
		t.Fatalf("unexpected transfer shape: %+v", tr)
	}
	if got := tr.source.Source(); got != HttpS {
		t.Fatalf("server-mode source should be served by the http server client, got %q", got)
	}
}

// 传输模式：空target在库层同样必须显式报错（与CLI gate同构），且错误信息指向缺失项。
func TestInitClientTransferModeRequiresTarget(t *testing.T) {
	isolateHostConfigEnv(t)
	oldOpt, oldLog := opt, log
	setupFixturesLog(t)
	defer func() { opt, log = oldOpt, oldLog }()

	src := filepath.Join(t.TempDir(), "only-source.bin")
	if err := os.WriteFile(src, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	tr, err := InitClient(&base.Options{Source: src}) // Server/Target均空 → 传输模式缺target
	if err == nil || !strings.Contains(err.Error(), "target") {
		t.Fatalf("want explicit missing-target error, got tr=%+v err=%v", tr, err)
	}
}
