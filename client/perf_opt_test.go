package client

import (
	"bytes"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

/*
A类优化的正确性保障：大缓冲复制必须与io.Copy数据语义逐字节一致，
且经过retryReader的断流场景下大buffer读取依旧能完整恢复。
*/
func TestCopyBufferedByteIdentical(t *testing.T) {
	for _, size := range []int{1, 4095, 4096, copyBufferSize - 7, copyBufferSize, copyBufferSize + 3, 3 << 20} {
		src := make([]byte, size)
		if _, err := rand.Read(src); err != nil { // 随机内容才能暴露缓冲边界错误
			t.Fatal(err)
		}

		var viaCopy, viaBuffered bytes.Buffer
		if _, err := io.Copy(&viaCopy, bytes.NewReader(src)); err != nil {
			t.Fatal(err)
		}
		if err := copyBuffered(&viaBuffered, bytes.NewReader(src)); err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(viaCopy.Bytes(), viaBuffered.Bytes()) || len(viaBuffered.Bytes()) != size {
			t.Fatalf("size %d: copy semantics diverged", size)
		}
	}
}

func TestRetryReaderWithLargeBuffers(t *testing.T) {
	data := make([]byte, 4<<20) // 4MB > copyBufferSize，强制大p多次穿越断点
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}

	var opens []int64
	open := flakyOpen(data, func(call int) int {
		switch call {
		case 0:
			return 1 << 20 // 首连接交付1MB后断
		case 1:
			return (3 << 20) - (1 << 20) // 第二连接再交付2MB（绝对偏移3MB处）再断
		default:
			return -1 // 之后正常到底
		}
	}, &opens)

	rr := &retryReader{open: open, backoff: time.Millisecond}
	cur, err := open(0)
	if err != nil {
		t.Fatal(err)
	}
	rr.cur = cur

	var got bytes.Buffer
	buf := make([]byte, copyBufferSize) // 大缓冲：与生产路径一致的读取粒度
	if _, err := io.CopyBuffer(&got, rr, buf); err != nil {
		t.Fatalf("large-buffer recovery failed: %v", err)
	}
	if !bytes.Equal(got.Bytes(), data) {
		t.Fatalf("content mismatch after large-buffer recoveries: got %d bytes want %d", got.Len(), len(data))
	}
	if len(opens) != 3 {
		t.Fatalf("expected exactly 2 reconnects, opens=%v", opens)
	}
}

// B类优化：目标不存在 → 跳过校验探测（src.Md5保持为空即证据），且数据完整、账本正常。
func TestTransferSkipsValidationWhenTargetAbsent(t *testing.T) {
	dir := t.TempDir()
	srcContent := bytes.Repeat([]byte("payload"), 1024) // 8KB < fileSizeLimit，旧逻辑会全量读源算MD5

	srcPath := filepath.Join(dir, "src.bin")
	if err := os.WriteFile(srcPath, srcContent, os.ModePerm); err != nil {
		t.Fatal(err)
	}
	src, err := NewLocal().newFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}

	dstPath := filepath.Join(dir, "sub", "dst.bin") // 目录与文件都不存在，同时覆盖mkParent路径
	tr := newTestTransfer(t)
	dst := &File{Path: dstPath, client: NewLocal()} // 未经stat的目标：Size=0、不存在

	if err := tr.Transfer(src, dst); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("target should have been created (incl. parent dirs): %v", err)
	}
	if !bytes.Equal(got, srcContent) {
		t.Fatal("transferred content mismatch")
	}

	if src.Md5 != "" {
		t.Fatal("absent target must skip source checksum probe (src.Md5 should remain empty)")
	}
	rec, ok := tr.state.Get(transferKey(src, dst))
	if !ok || rec.Status != RecordDone {
		t.Fatalf("done ledger record expected even on skipped-validation path: %+v (ok=%v)", rec, ok)
	}
}

// B类优化的反向保障：目标存在时必须照常校验（既有脏文件重写用例依赖于此，此处显式断言探测发生）。
func TestTransferStillValidatesWhenTargetPresent(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.bin")
	if err := os.WriteFile(srcPath, []byte("AAAAAAAAAA"), os.ModePerm); err != nil {
		t.Fatal(err)
	}
	dstPath := filepath.Join(dir, "dst.bin")
	if err := os.WriteFile(dstPath, []byte("BBBBBBBBBB"), os.ModePerm); err != nil {
		t.Fatal(err)
	}

	src, _ := NewLocal().newFile(srcPath)
	dst, _ := NewLocal().newFile(dstPath)
	tr := newTestTransfer(t)

	if err := tr.Transfer(src, dst); err != nil {
		t.Fatal(err)
	}
	if src.Md5 == "" || dst.Md5 == "" {
		t.Fatal("present target must go through checksum validation (both sides should carry Md5)")
	}
	got, _ := os.ReadFile(dstPath)
	if string(got) != "AAAAAAAAAA" {
		t.Fatalf("dirty same-size target must be rewritten, got %q", got)
	}
}
