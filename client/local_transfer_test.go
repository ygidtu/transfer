package client

import (
	"bytes"
	"crypto/md5"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/schollz/progressbar/v3"
	"github.com/ygidtu/transfer/base"
	"go.uber.org/zap"
)

// TestMain 初始化client包级全局变量，使白盒测试无需CLI环境
func TestMain(m *testing.M) {
	log = zap.NewNop().Sugar()
	opt = &base.Options{}
	os.Exit(m.Run())
}

func silentBar() *progressbar.ProgressBar {
	return progressbar.NewOptions64(-1, progressbar.OptionSetWriter(io.Discard))
}

// localFile 在dir下写入content并返回绑定LocalClient的File对象
func localFile(t *testing.T, dir, name string, content []byte) *File {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, content, os.ModePerm); err != nil {
		t.Fatal(err)
	}
	f, err := NewLocal().newFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func newTestTransfer(t *testing.T) *Transfer {
	t.Helper()
	return &Transfer{bar: silentBar(), state: newStateAt(filepath.Join(t.TempDir(), "state.json"))}
}

// TestTransferEqualSizeMismatchRewrites 是H2的端到端回归：
// 目标存在同尺寸脏文件时，必须截断重写而不是append翻倍。
func TestTransferEqualSizeMismatchRewrites(t *testing.T) {
	dir := t.TempDir()
	srcContent := []byte("AAAAAAAAAA")
	dstContent := bytes.Repeat([]byte("B"), len(srcContent)) // 同尺寸、内容不同

	src := localFile(t, dir, "src.txt", srcContent)
	dst := localFile(t, dir, "dst.txt", dstContent)

	tr := newTestTransfer(t)
	if err := tr.Transfer(src, dst); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(dst.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, srcContent) {
		t.Fatalf("dst should be rewritten to src content, got %q (len=%d)", got, len(got))
	}

	rec, ok := tr.state.Get(transferKey(src, dst))
	if !ok || rec.Status != RecordDone || rec.DstSize != int64(len(srcContent)) {
		t.Fatalf("expected done ledger record, got %+v (ok=%v)", rec, ok)
	}
}

// TestTransferRewritesWhenSourceChangedAfterDone 固化E2E发现的场景：
// 账本记过done、之后源被改成更大的内容——目标必须整体重写，而不是按size追加（旧行为会损坏）。
func TestTransferRewritesWhenSourceChangedAfterDone(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.txt")

	// 第一轮：6字节源完成传输并落done账本
	if err := os.WriteFile(srcPath, []byte("hello\n"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	srcV1, _ := NewLocal().newFile(srcPath)
	dstPath := filepath.Join(dir, "dst.txt")
	if err := os.WriteFile(dstPath, []byte("hello\n"), os.ModePerm); err != nil {
		t.Fatal(err)
	}

	tr := newTestTransfer(t)
	dstV1, _ := NewLocal().newFile(dstPath)
	key := transferKey(srcV1, dstV1)
	tr.state.Set(key, FileRecord{Status: RecordDone, SrcSize: 6, SrcModUnix: srcV1.ModUnix, DstSize: 6})

	// 源被改大（8字节），账本done签名不再匹配 → staleDone路径
	if err := os.WriteFile(srcPath, []byte("changed!"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	srcV2, _ := NewLocal().newFile(srcPath)

	if srcV1.ModUnix == srcV2.ModUnix && srcV1.Size == srcV2.Size {
		t.Skip("filesystem did not register the source change")
	}
	dstV2, _ := NewLocal().newFile(dstPath)
	if err := tr.Transfer(srcV2, dstV2); err != nil {
		t.Fatal(err)
	}

	got, _ := os.ReadFile(dstPath)
	if string(got) != "changed!" {
		t.Fatalf("dst must be exactly the new source content, got %q", got)
	}
	rec, _ := tr.state.Get(key)
	if rec.Status != RecordDone || rec.DstSize != 8 {
		t.Fatalf("expected fresh done record, got %+v", rec)
	}
}

// TestTransferResumesHeadVerifiedFragment 覆盖续传：目标确实是源的前4字节残片时，
// 现场前缀校验通过 → 从断点追加，最终内容完整且落done账本。不依赖任何历史记账。
func TestTransferResumesHeadVerifiedFragment(t *testing.T) {
	dir := t.TempDir()
	srcContent := []byte("0123456789")

	srcPath := filepath.Join(dir, "src.txt")
	if err := os.WriteFile(srcPath, srcContent, os.ModePerm); err != nil {
		t.Fatal(err)
	}
	src, err := NewLocal().newFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}

	dst := localFile(t, dir, "dst.txt", srcContent[:4]) // 模拟中断在4字节处的真残片
	tr := newTestTransfer(t)

	if err := tr.Transfer(src, dst); err != nil {
		t.Fatal(err)
	}

	got, _ := os.ReadFile(dst.Path)
	if !bytes.Equal(got, srcContent) {
		t.Fatalf("resumed file mismatch: got %q", got)
	}
	rec, ok := tr.state.Get(transferKey(src, dst))
	if !ok || rec.Status != RecordDone || rec.DstSize != int64(len(srcContent)) {
		t.Fatalf("expected done record after resume, got %+v (ok=%v)", rec, ok)
	}
}

// TestTransferLegacyResumeWithoutState 验证向后兼容：即使账本为空，真残片经头段校验后照常续传。
func TestTransferLegacyResumeWithoutState(t *testing.T) {
	dir := t.TempDir()
	srcContent := []byte("abcdefghij")

	srcPath := filepath.Join(dir, "src.txt")
	if err := os.WriteFile(srcPath, srcContent, os.ModePerm); err != nil {
		t.Fatal(err)
	}
	src, err := NewLocal().newFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}

	dst := localFile(t, dir, "dst.txt", srcContent[:6])
	tr := newTestTransfer(t) // 空账本，无partial记录 → legacy路径

	if err := tr.Transfer(src, dst); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dst.Path)
	if !bytes.Equal(got, srcContent) {
		t.Fatalf("legacy resume mismatch: got %q", got)
	}
	rec, _ := tr.state.Get(transferKey(src, dst))
	if rec.Status != RecordDone {
		t.Fatalf("legacy run should still record done, got %+v", rec)
	}
}

// TestTransferSkipsWhenLedgerMatches 验证快速跳过：账本done且源签名未变时零读取放行，
// 即使目标内容当前已损坏也不重读（有意的启发式，见stateSkipOK注释）。
func TestTransferSkipsWhenLedgerMatches(t *testing.T) {
	dir := t.TempDir()
	srcContent := []byte("ledger-skip-payload")

	srcPath := filepath.Join(dir, "src.txt")
	if err := os.WriteFile(srcPath, srcContent, os.ModePerm); err != nil {
		t.Fatal(err)
	}
	src, _ := NewLocal().newFile(srcPath)
	dst := localFile(t, dir, "dst.txt", bytes.Repeat([]byte("X"), len(srcContent)))

	tr := newTestTransfer(t)
	key := transferKey(src, dst)
	tr.state.Set(key, FileRecord{
		Status: RecordDone, SrcSize: int64(len(srcContent)),
		SrcModUnix: src.ModUnix, DstSize: int64(len(srcContent)),
	})

	if err := tr.Transfer(src, dst); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dst.Path)
	if !bytes.Equal(got, bytes.Repeat([]byte("X"), len(srcContent))) {
		t.Fatal("ledger-matched transfer should not touch dst")
	}

	// 源mtime变化后必须退回完整校验（防"同尺寸换内容"漏检）
	info, err := os.Stat(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	newMT := info.ModTime().Add(10 * time.Second)
	if err := os.Chtimes(srcPath, newMT, info.ModTime()); err != nil {
		t.Fatal(err)
	}
	src2, _ := NewLocal().newFile(srcPath)
	if src2.ModUnix == src.ModUnix {
		t.Skip("filesystem mtime granularity too coarse to test invalidation")
	}
	tr2 := newTestTransfer(t)
	tr2.state = tr.state // 复用同一账本（done记录仍在）
	dst2 := localFile(t, dir, "dst2.txt", bytes.Repeat([]byte("Y"), len(srcContent)))
	if err := tr2.Transfer(src2, dst2); err != nil {
		t.Fatal(err)
	}
	got2, _ := os.ReadFile(dst2.Path)
	if !bytes.Equal(got2, srcContent) {
		t.Fatalf("changed source must be re-validated and rewritten, got %q", got2)
	}
}

// TestLocalGetMd5IncludesTail 回归H1的本地形态：>fileSizeLimit时MD5必须严格等于
// md5(头capacity/2字节 || 尾capacity/2字节)，尾部漏读会立刻在此失败。
func TestLocalGetMd5IncludesTail(t *testing.T) {
	dir := t.TempDir()
	size := fileSizeLimit + 4096

	head := bytes.Repeat([]byte("H"), int(capacity/2))
	tail := bytes.Repeat([]byte("T"), int(capacity/2))
	data := make([]byte, size) // 中段保持全零
	copy(data, head)
	copy(data[size-capacity/2:], tail)

	p := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(p, data, os.ModePerm); err != nil {
		t.Fatal(err)
	}
	f, err := NewLocal().newFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.GetMd5(); err != nil {
		t.Fatal(err)
	}

	joined := append(append([]byte{}, head...), tail...)
	want := fmt.Sprintf("%x", md5.Sum(joined))
	if f.Md5 != want {
		t.Fatalf("head+tail md5 mismatch:\n got %s\nwant %s", f.Md5, want)
	}

	// 仅尾部不同的两个大文件必须产生不同MD5（证明尾段确实被读入）
	data2 := make([]byte, size)
	copy(data2, head)
	copy(data2[size-capacity/2:], bytes.Repeat([]byte("U"), int(capacity/2)))
	p2 := filepath.Join(dir, "big2.bin")
	if err := os.WriteFile(p2, data2, os.ModePerm); err != nil {
		t.Fatal(err)
	}
	f2, _ := NewLocal().newFile(p2)
	if err := f2.GetMd5(); err != nil {
		t.Fatal(err)
	}
	if f2.Md5 == f.Md5 {
		t.Fatal("tail-differing files must not share the same partial md5")
	}
}
