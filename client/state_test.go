package client

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestStateStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")

	s := newStateAt(path)
	if _, ok := s.Get("k1"); ok {
		t.Fatal("fresh store should be empty")
	}

	rec := FileRecord{Status: "partial", SrcSize: 100, DstSize: 40} // 账本层按字符串透传，历史状态值仍可读取
	s.Set("k1", rec)

	got, ok := s.Get("k1")
	if !ok || got.Status != "partial" || got.SrcSize != 100 || got.DstSize != 40 {
		t.Fatalf("unexpected record after Set: %+v (ok=%v)", got, ok)
	}

	// 重新加载应能从磁盘恢复（验证落盘JSON合法且可回放）
	reloaded := newStateAt(path)
	got2, ok := reloaded.Get("k1")
	if !ok || got2.DstSize != 40 {
		t.Fatalf("record not persisted: %+v (ok=%v)", got2, ok)
	}

	// done记录覆盖partial记录
	s.Set("k1", FileRecord{Status: RecordDone, SrcSize: 100, DstSize: 100})
	got3, _ := reloaded.Get("k1") // reloaded是旧快照，不受影响——证明无别名共享
	if got3.Status != "partial" {
		t.Fatal("reloaded snapshot should be isolated from live store")
	}
	got4, _ := s.Get("k1")
	if got4.Status != RecordDone {
		t.Fatalf("live store not updated: %+v", got4)
	}

	// 原子写不应残留tmp文件
	dir := filepath.Dir(path)
	matches, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("temp files left behind: %v (%v)", matches, err)
	}
}

func TestStateStoreVersionEvolution(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	// 未来版本的账本：应整体作废、按全新开始，而不是崩溃或误用旧数据
	future := `{"version":99,"entries":{"k1":{"status":"done","srcSize":1}}}`
	if err := os.WriteFile(path, []byte(future), os.ModePerm); err != nil {
		t.Fatal(err)
	}

	s := newStateAt(path)
	if _, ok := s.Get("k1"); ok {
		t.Fatal("entries from unknown-version state must be discarded")
	}
	s.Set("k2", FileRecord{Status: RecordDone, SrcSize: 1})

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk State
	if err := json.Unmarshal(data, &onDisk); err != nil {
		t.Fatalf("persisted state is not valid JSON: %v", err)
	}
	if onDisk.Version != stateVersion || len(onDisk.Entries) != 1 {
		t.Fatalf("unexpected persisted state: %+v", onDisk)
	}
}

func TestStateStoreCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), os.ModePerm); err != nil {
		t.Fatal(err)
	}

	s := newStateAt(path) // 不应panic，应降级为全新账本
	s.Set("k", FileRecord{Status: RecordDone})
	got, ok := s.Get("k")
	if !ok || got.Status != RecordDone {
		t.Fatalf("corrupt-state fallback failed: %+v (ok=%v)", got, ok)
	}
}

func TestStateStoreNilSafe(t *testing.T) {
	var s *StateStore // InitClient失败时的降级形态
	s.Set("k", FileRecord{})
	if _, ok := s.Get("k"); ok {
		t.Fatal("nil store must report miss")
	}
}

func TestResolveStatePath(t *testing.T) {
	t.Setenv(StateFileEnv, "") // 确保不受外部环境干扰

	dir := t.TempDir()
	localTarget := &File{Path: filepath.Join(dir, "downloads"), IsFile: false, client: NewLocal()}
	remoteSrc := &File{Path: "/srv/data", client: &FtpClient{}}
	localSrc := &File{Path: dir, IsFile: false, client: NewLocal()}

	// 下载场景：账本就在目标根目录下（即使源也是本地，仍以目标为准）
	got, err := resolveStatePath(localSrc, localTarget)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "downloads", "state.json"); got != want {
		t.Fatalf("download: got %s, want %s", got, want)
	}

	// 目标是本地文件时：写到其所在目录（与传输落点一致）
	dstFile := &File{Path: filepath.Join(dir, "out.bin"), IsFile: true, client: NewLocal()}
	got, err = resolveStatePath(remoteSrc, dstFile)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "state.json"); got != want {
		t.Fatalf("download to file target: got %s, want %s", got, want)
	}

	// 上传场景：目标在远端，账本放回本地输入目录（绝不写家目录）
	got, err = resolveStatePath(localSrc, remoteSrc)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "state.json"); got != want {
		t.Fatalf("upload: ledger should live in source dir, got %s", got)
	}

	// 上传且源是单个文件：写到该文件所在目录
	got, err = resolveStatePath(&File{Path: filepath.Join(dir, "a.bin"), IsFile: true, client: NewLocal()}, remoteSrc)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "state.json"); got != want {
		t.Fatalf("upload single file: got %s", got)
	}

	// 两端都不是本地：不启用账本（调用方降级为旧行为）
	got, err = resolveStatePath(
		&File{Path: "/a", client: &FtpClient{}},
		&File{Path: "/b", client: &SftpClient{}},
	)
	if err == nil || got != "" {
		t.Fatalf("remote->remote must disable ledger, got %q (%v)", got, err)
	}

	// 环境变量优先于一切场景（包括上传和remote→remote）
	custom := filepath.Join(t.TempDir(), "custom.json")
	t.Setenv(StateFileEnv, custom)
	for _, pair := range [][2]*File{{localSrc, localTarget}, {localSrc, remoteSrc}} {
		got, err = resolveStatePath(pair[0], pair[1])
		if err != nil || got != custom {
			t.Fatalf("env override failed: %s (%v)", got, err)
		}
	}
}

func TestStateStoreCleanup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := newStateAt(path)
	s.Set("k", FileRecord{Status: RecordDone})
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}

	s.Cleanup() // 整轮成功后的清理：文件应消失且幂等、nil安全
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("ledger file should be removed, got err=%v", err)
	}
	s.Cleanup()

	var nilStore *StateStore
	nilStore.Cleanup() // 不应panic
}

func TestIsLedgerEntry(t *testing.T) {
	dir := t.TempDir()

	// 账本保留名：任何位置（含历史运行留下的）都过滤，防止被当数据同步走
	for _, p := range []string{
		filepath.Join(dir, "state.json"),
		filepath.Join(dir, "sub", "state.json"),
	} {
		if !IsLedgerEntry(&File{Path: p}) {
			t.Fatalf("ledger name must be filtered: %s", p)
		}
	}

	// 普通文件与相近名字不受影响
	for _, p := range []string{"data/state.json.bak", "state.txt", dir, "mystate"} {
		if IsLedgerEntry(&File{Path: p}) {
			t.Fatalf("must not filter regular file: %s", p)
		}
	}
	if IsLedgerEntry(nil) {
		t.Fatal("nil must not be filtered")
	}
}
