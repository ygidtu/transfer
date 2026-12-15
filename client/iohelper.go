package client

import "io"

/*
copyBufferSize 传输复制的统一缓冲大小。

选512KB的理由（A类优化，对应CHANGELOG [0.2.3]）：
  - pkg/sftp对len(b)>maxPacket(默认32KB)的ReadAt会自动拆分为多个READ请求并发流水线化
    （见pkg/sftp client.go ReadAt注释"overlapping round trip times"），高RTT链路下单次调用
    可携带16个包在途，突破 io.Copy 默认32KB缓冲造成的"每RTT仅一包"吞吐天花板；
  - 再大收益递减（受maxConcurrentRequests与内存约束），512KB对每个并发worker的额外占用可忽略。

注意：性能结论中"高RTT链路×N"的部分需在真实链路压测确认；本地回环场景预期无回归。
*/
const copyBufferSize = 512 << 10 // 512 KiB

// copyBuffered 以统一大缓冲执行 io.Copy：远端读源经由本路径时，pkg/sftp可将其转化为
// 并发流水线化的READ请求组；本地文件写入侧同时减少syscall次数。数据语义与io完全一致。
func copyBuffered(dst io.Writer, src io.Reader) error {
	buf := make([]byte, copyBufferSize)
	_, err := io.CopyBuffer(dst, src, buf)
	return err
}
