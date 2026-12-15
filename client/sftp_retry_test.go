package client

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"
)

/*
flakyStream 模拟一条SFTP读流：从绝对偏移start交付数据，最多交付budget字节后永久断开
（连接一旦损坏不会中途复活）；budget<0表示正常到底。
*/
type flakyStream struct {
	data    []byte
	pos     int // 整份数据中的绝对偏移
	allowTo int // 本实例允许交付到的绝对偏移上限
}

func (f *flakyStream) Read(p []byte) (int, error) {
	if f.pos >= len(f.data) {
		return 0, io.EOF
	}
	if f.allowTo >= 0 && f.pos >= f.allowTo {
		return 0, errors.New("simulated network drop") // 连接一旦断开不会中途复活
	}

	n := len(p)
	if remain := len(f.data) - f.pos; n > remain {
		n = remain
	}
	if f.allowTo >= 0 && f.pos+n > f.allowTo { // 断点在chunk内部时精确截断到断点
		n = f.allowTo - f.pos
	}
	copy(p, f.data[f.pos:f.pos+n])
	f.pos += n
	return n, nil
}

func (f *flakyStream) Close() error { return nil }

// flakyOpen 构造open闭包：第call次重连的实例按pick(call)决定交付预算（-1为正常）。
// opens记录每次打开时的已消费偏移，用于断言"断点续传位置正确"。
func flakyOpen(data []byte, pick func(call int) int, opens *[]int64) func(int64) (io.ReadCloser, error) {
	call := 0
	return func(consumed int64) (io.ReadCloser, error) {
		*opens = append(*opens, consumed)
		budget := pick(call)
		call++
		allowTo := -1
		if budget >= 0 {
			allowTo = int(consumed) + budget
		}
		return &flakyStream{data: data, pos: int(consumed), allowTo: allowTo}, nil
	}
}

func TestRetryReaderRecoversFromDrops(t *testing.T) {
	data := bytes.Repeat([]byte("payload-bytes-"), 1024) // ~14KB
	var opens []int64
	// 首连接交付到绝对500断开；重连后交付到9000再断；第三次正常到底
	open := flakyOpen(data, func(call int) int {
		return []int{500, 8500, -1}[min(call, 2)]
	}, &opens)

	rr := &retryReader{open: open, backoff: time.Millisecond} // 测试加速，生产默认1s起步指数退避
	cur, err := open(0)
	if err != nil {
		t.Fatal(err)
	}
	rr.cur = cur

	got, err := io.ReadAll(rr)
	if err != nil {
		t.Fatalf("retryReader should recover and deliver full content: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("content mismatch after recovery: got %d bytes want %d", len(got), len(data))
	}

	if len(opens) != 3 || opens[1] != 500 || opens[2] != 9000 {
		t.Fatalf("reconnects must resume exactly at consumed offsets, got %v", opens)
	}
}

func TestRetryReaderGivesUpAfterMaxFailures(t *testing.T) {
	data := []byte("never-delivered")
	var opens []int64
	open := flakyOpen(data, func(int) int { return 0 }, &opens) // 每个实例零字节即断，open本身成功

	rr := &retryReader{open: open, backoff: time.Millisecond}
	cur, _ := open(0)
	rr.cur = cur

	if _, err := io.ReadAll(rr); err == nil {
		t.Fatal("persistent failure must eventually surface as error")
	}
	if len(opens) > maxConsecutiveReadFails+2 {
		t.Fatalf("retry count unbounded: %d opens", len(opens))
	}
}

func TestRetryReaderEOFNotRetried(t *testing.T) {
	data := []byte("clean-end")
	var opens []int64
	open := flakyOpen(data, func(int) int { return -1 }, &opens) // 永不断开

	rr := &retryReader{open: open, backoff: time.Millisecond}
	cur, _ := open(0)
	rr.cur = cur

	got, err := io.ReadAll(rr)
	if err != nil || string(got) != "clean-end" {
		t.Fatalf("clean read failed: %q (%v)", got, err)
	}
	if _, err := rr.Read(make([]byte, 4)); err != io.EOF {
		t.Fatal("Read after EOF must stay in terminal state returning io.EOF")
	}
	if len(opens) != 1 {
		t.Fatalf("EOF path must never reopen: %v", opens)
	}
}

func TestSshKeepAliveStarts(t *testing.T) {
	// x/crypto没有内置keepalive配置项，行为验证聚焦于startKeepAlive的启停语义：
	// sshClient为nil时goroutine应立即退出、不panic（真实连接路径由集成环境覆盖）。
	cliConf := &SftpClient{}
	cliConf.startKeepAlive() // 不应阻塞或panic；15s内无tick也无副作用
}
