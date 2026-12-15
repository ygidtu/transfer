package client

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"
)

// failMidReader 交付到指定绝对偏移后开始报错——模拟传输中途SSH连接死亡。
type failMidReader struct {
	data     []byte
	pos      int // 已交付字节数（=整份数据中的绝对偏移）
	failFrom int // pos到达该值后所有Read报错
}

func (f *failMidReader) Read(p []byte) (int, error) {
	if f.pos >= len(f.data) {
		return 0, io.EOF
	}
	if f.pos >= f.failFrom {
		return 0, errors.New("ssh: transport endpoint is not connected")
	}
	n := copy(p, f.data[f.pos:])
	if f.pos+n > f.failFrom { // 断点前的最后一次交付精确截断在边界，偏移可复现
		n = f.failFrom - f.pos
	}
	f.pos += n
	return n, nil
}

/*
TestSftpReaderHealsMidStreamFailure 验证"整条连接死亡"下的会话级自愈全链路：

	读流中途断 → retryReader退避重开失败（open第2次注入错误=会话已死）
	→ reader触发redial（reconnectFn缝计数）→ 重拨成功后按已消费偏移续开（open第3次）
	→ 上层拿到的字节流与原始内容逐字节一致。

这正是真实网络波动下的恢复路径组合；生产链路演练受测试机限制（internal-sftp无独立进程、
客户端侧精确断流需root），建议上线后择窗做一次人工拔线演练补充端到端证据。
*/
func TestSftpReaderHealsMidStreamFailure(t *testing.T) {
	payload := bytes.Repeat([]byte("heal-mid-"), 8192) // ~64KB

	openCalls, redialCalls := 0, 0
	halfWay := len(payload) / 2

	cliConf := &SftpClient{Host: &Proxy{Host: "fake", Port: "22"}}
	cliConf.openFileFn = func(path string, offset int64) (io.ReadCloser, error) {
		openCalls++
		switch openCalls {
		case 1:
			return io.NopCloser(&failMidReader{data: payload, failFrom: halfWay}), nil // 中途会死的首流
		case 2:
			return nil, errors.New("ssh: connection reset by peer") // 会话仍死的重开尝试
		default:
			if int64(offset) != int64(halfWay) {
				t.Errorf("reopen offset = %d, want exactly the consumed %d", offset, halfWay)
			}
			return io.NopCloser(bytes.NewReader(payload[offset:])), nil // 重拨后从断点续传
		}
	}
	cliConf.reconnectFn = func() error { redialCalls++; return nil }

	r, err := cliConf.reader("/remote/f.bin", 0)
	if err != nil {
		t.Fatal(err)
	}
	rr := r.(*retryReader)
	rr.backoff = time.Millisecond // 测试加速；生产默认1s起指数退避至30s

	got, err := io.ReadAll(rr)
	if err != nil {
		t.Fatalf("self-heal failed: %v (openCalls=%d redials=%d)", err, openCalls, redialCalls)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("content mismatch after heal: got %d bytes want %d", len(got), len(payload))
	}
	if openCalls != 3 || redialCalls != 1 {
		t.Fatalf("unexpected call pattern: opens=%d redials=%d (want 3/1)", openCalls, redialCalls)
	}
}

// TestSftpReaderPersistentOutageGivesUp 会话彻底不可恢复（重拨持续失败）时必须在有限次数后上报错误，
// 而不是无限重试——上层据此计为失败文件、账本保留供下轮续传。
func TestSftpReaderPersistentOutageGivesUp(t *testing.T) {
	openCalls, redialCalls := 0, 0

	cliConf := &SftpClient{Host: &Proxy{Host: "fake", Port: "22"}}
	cliConf.openFileFn = func(path string, offset int64) (io.ReadCloser, error) {
		openCalls++
		if openCalls == 1 {
			return io.NopCloser(&failMidReader{data: []byte("x"), failFrom: 0}), nil // 首个字节就断
		}
		return nil, errors.New("ssh: network is unreachable") // 会话与重拨双双失败
	}
	cliConf.reconnectFn = func() error { redialCalls++; return errors.New("dial tcp: no route to host") }

	r, err := cliConf.reader("/remote/f.bin", 0)
	if err != nil {
		t.Fatal(err)
	}
	rr := r.(*retryReader)
	rr.backoff = time.Millisecond

	start := time.Now()
	_, readErr := io.ReadAll(rr)
	if readErr == nil {
		t.Fatal("persistent outage must surface an error")
	}
	if openCalls > maxConsecutiveReadFails+2 || redialCalls == 0 {
		t.Fatalf("retry accounting wrong: opens=%d redials=%d", openCalls, redialCalls)
	}
	if time.Since(start) > 30*time.Second {
		t.Fatal("give-up took unreasonably long even with fast backoff")
	}
}
