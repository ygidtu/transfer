package client

import (
	"bytes"
	"fmt"
	"github.com/k0kubun/go-ansi"
	"github.com/schollz/progressbar/v3"
	"github.com/ygidtu/transfer/base"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// bytesBar 自定义的progress风格，用以展示文件的读写进度
func bytesBar(size int64, name string) *progressbar.ProgressBar {
	if len(name) > 50 {
		name = fmt.Sprintf("%s...", name[0:51])
	}

	return progressbar.NewOptions(int(size),
		progressbar.OptionSetWriter(ansi.NewAnsiStderr()), // 使用ansi防止奇怪的换行等显示错误
		progressbar.OptionUseANSICodes(true),              // avoid progressbar downsize error
		progressbar.OptionEnableColorCodes(true),
		progressbar.OptionShowBytes(true),
		progressbar.OptionSetDescription(name),
		progressbar.OptionFullWidth(),
		progressbar.OptionThrottle(65*time.Millisecond),
		progressbar.OptionSetRenderBlankState(true),
		progressbar.OptionSpinnerType(14),
		progressbar.OptionShowCount(),
		progressbar.OptionOnCompletion(func() {
			fmt.Fprint(os.Stderr, "\n")
		}),
		progressbar.OptionSetWidth(10),
		progressbar.OptionSetTheme(progressbar.Theme{
			Saucer:        "[green]=[reset]",
			SaucerHead:    "[green]>[reset]",
			SaucerPadding: " ",
			BarStart:      "[",
			BarEnd:        "]",
		}))
}

// Transfer 文件对文件的传输对象
type Transfer struct {
	source     *File                    // 输入的源文件或源目录地址，不指代目录下的其他文件
	target     *File                    // 目标文件
	bar        *progressbar.ProgressBar // 传输进度条
	concurrent int                      // 并行数量
	state      *StateStore              // 续传状态账本，可为nil（降级为无账本旧行为）
}

/*
decideWrite 根据源/目标大小与"目标是否确为源的头部残片"决定写入方式。

  - dst为空 → 全新写入（append到空文件等价于覆写）。
  - src<=dst（含同尺寸但校验不等）→ 截断重写(H2：旧实现会append翻倍损坏)。
  - prefixOK且dst>0 → 从dst.Size续传。prefixOK由调用方现场比对两端头部字节得出，
    不信任任何历史记录——"我们记过账"不等于"目标是我们留下的残片"(E2E曾复现盲信
    partial记录导致追加损坏)。存量老用户的真中断残片因头段一致同样能安全续传。
  - 其余（目标是别的来源的文件）→ 截断重写并告警。
*/
func decideWrite(srcSize, dstSize int64, prefixOK bool) (resumeFrom int64, trunc bool) {
	switch {
	case dstSize <= 0:
		return 0, false
	case srcSize <= dstSize || !prefixOK:
		return 0, true
	default:
		return dstSize, false
	}
}

// prefixProbeBytes 续传前校验目标残片时，从两端各读取的比对字节数。
// 取8KB：足以识别"目标是别的文件/旧版本源"的绝大多数情形，代价可忽略（两次小范围读）。
const prefixProbeBytes = 8192

/*
samePrefixBytes 比较src与dst的前n字节是否一致；任一读取失败视为不一致（宁可重写不可损坏）。
仅在 0<dst.Size<src.Size 时调用，因此两端都保证有n字节可读。
*/
func samePrefixBytes(src, dst *File, n int64) bool {
	ra, err := src.Reader(0)
	if err != nil {
		log.Warnf("resume check: cannot read source head (%v)", err)
		return false
	}
	defer ra.Close()

	rb, err := dst.Reader(0)
	if err != nil {
		log.Warnf("resume check: cannot read target head (%v)", err)
		return false
	}
	defer rb.Close()

	bufA, bufB := make([]byte, n), make([]byte, n)
	if _, err := io.ReadFull(ra, bufA); err != nil {
		log.Warnf("resume check: short read on source head (%v)", err)
		return false
	}
	if _, err := io.ReadFull(rb, bufB); err != nil {
		log.Warnf("resume check: short read on target head (%v)", err)
		return false
	}
	return bytes.Equal(bufA, bufB)
}

// stateSkipOK 判断能否走"零读取快速跳过"：账本标记done、源签名(size+mtime)未变、目标大小吻合。
// 任一信息缺失（如源mtime未知）都退回完整校验路径，宁可多算不可错跳。
func (transfer *Transfer) stateSkipOK(key string, src, dst *File, rec FileRecord) bool {
	if transfer.state == nil || rec.Status != RecordDone {
		return false
	}
	if rec.SrcSize != src.Size || rec.DstSize != src.Size {
		return false
	}
	// 源签名含mtime时才允许跳过；双方任一为0(未知)则保守校验
	if rec.SrcModUnix == 0 || src.ModUnix == 0 || rec.SrcModUnix != src.ModUnix {
		return false
	}
	return dst.Size == src.Size && dst.IsFile
}

// Describe 更改进度条指示文本
func (transfer *Transfer) Describe(msg string) {
	//transfer.bar.Clear()
	transfer.bar.Describe(msg)
}

/*
GetTarget 根据源文件地址生成目标文件地址
@src: 源文件地址
*/
func (transfer *Transfer) GetTarget(src *File) *File {
	return src.GetTarget(transfer.source, transfer.target)
}

/*
validate 检查要传输的两个源文件和目标文件的MD5是否对应
@src: 要传输的源文件，若transfer.source为文件，则src为该文件；否则为该目录下的子文件
@dst: 对应的目标文件
*/
func (transfer *Transfer) validate(src *File, dst *File) (bool, error) {
	if err := src.GetMd5(); err != nil {
		return false, err
	}

	if err := dst.GetMd5(); err != nil {
		return false, err
	}

	return src.Md5 == dst.Md5, nil
}

/*
Transfer 开始传输文件
@src: 要传输的源文件，若transfer.source为文件，则src为该文件；否则为该目录下的子文件
@dst: 对应的目标文件
*/
func (transfer *Transfer) Transfer(src *File, dst *File) error {
	log.Debugf("transfer %v -> %v", src.Path, dst.Path)

	// 快速跳过：账本已记录该传输完成且源/目标签名未变，免去双端MD5的全量读取
	key := transferKey(src, dst)
	if rec, ok := transfer.state.Get(key); ok && transfer.stateSkipOK(key, src, dst, rec) {
		log.Debugf("skip %v: verified by state ledger", src.Path)
		transfer.bar.Add(int(src.Size))
		return nil
	}

	// 目标不存在时没有可比较的对象：跳过双端校验探测。
	// 旧行为会先对源做MD5（<10MB时为整份网络/磁盘读取）再和一个必然缺失的目标比对失败，
	// 等于首传前静默多读一遍全部数据；此处短路后直接进入传输分支。存在性只探测一次复用。
	exists := dst.Exists()
	valid := false
	if exists {
		var verr error
		valid, verr = transfer.validate(src, dst)
		if verr != nil {
			log.Warnf("validate %v failed (%v), treating as mismatch", src.Path, verr)
		}
	} else {
		log.Debugf("target %v absent; skipping checksum probes", dst.Path)
	}

	if !valid {
		if dst.Source() == Aws && src.Source() != Local || src.Source() == Aws && dst.Source() != Local {
			// 修复：worker goroutine里log.Fatalf会绕过失败计数直接杀进程（一个坏文件对连坐全部）。
			// 改为返回普通错误——计入本轮failed、账本保留，其余文件照常传完。
			return fmt.Errorf("aws only can transfer data with local, not %s %s", src.Source(), dst.Source())
		}

		if !exists && filepath.Dir(dst.Path) != "/" {
			if mkErr := dst.MkParent(); mkErr != nil {
				return fmt.Errorf("failed to create directory for %v", dst.Path)
			}
		}

		// 续传前先验证目标真的是源的头部残片，盲信大小或历史账本都可能追加损坏(E2E实证)
		prefixOK := true // src<=dst或dst为空时不需要校验
		if src.Size > dst.Size && dst.Size > 0 {
			prefixOK = samePrefixBytes(src, dst, prefixProbeBytes)
		}

		resumeFrom, trunc := decideWrite(src.Size, dst.Size, prefixOK)
		if resumeFrom > 0 {
			log.Infof("resume %v from %d (head-verified)", dst.Path, resumeFrom)
			_ = transfer.bar.Add(int(resumeFrom))
		} else if trunc && dst.Size > 0 {
			if !prefixOK {
				log.Warnf("target %v is not a fragment of the source (src=%d dst=%d), rewriting", src.Path, src.Size, dst.Size)
			} else {
				log.Warnf("checksum mismatch for %v (src=%d dst=%d), rewriting from scratch", src.Path, src.Size, dst.Size)
			}
		}

		if dst.Source() == Aws {
			r, err := src.ReadSeeker()
			if err != nil {
				return err
			}
			defer r.Close()

			if err := dst.Write(r); err != nil {
				return err
			}
			transfer.bar.Add(int(src.Size))
		} else {
			r, err := src.Reader(resumeFrom)
			if err != nil {
				return err
			}
			defer r.Close()

			reader := progressbar.NewReader(r, transfer.bar)
			if err := dst.WriteAt(&reader, trunc); err != nil {
				return err
			}
		}

		// 完成：落done记录，供下轮快速跳过
		if transfer.state != nil {
			transfer.state.Set(key, FileRecord{
				Status: RecordDone, Src: fmt.Sprintf("%s:%s", src.Source(), src.Path),
				SrcSize: src.Size, SrcModUnix: src.ModUnix, DstSize: src.Size, SrcMd5: src.Md5,
			})
		}

	} else {
		transfer.bar.Add(int(src.Size))
	}
	return nil
}

// Start 启动传输过程
func (transfer *Transfer) Start() {
	if transfer.target == nil {
		if err := transfer.source.client.(*HttpClient).startServer(); err != nil {
			log.Fatal(err)
		}
		return
	}

	var wg sync.WaitGroup

	taskChan := make(chan *File)
	var failed int32 // 本轮失败的传输数，决定结束后是否保留账本
	for i := 0; i < transfer.concurrent; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				f, ok := <-taskChan

				if !ok {
					break
				}

				transfer.Describe(f.ID)
				if err := transfer.Transfer(f, transfer.GetTarget(f)); err != nil {
					atomic.AddInt32(&failed, 1)
					base.SugaredLog.Warn(err)
				}
			}
		}()
	}

	log.Debugf("source = %v", transfer.source)
	files, err := transfer.source.Children()
	if err != nil {
		base.SugaredLog.Fatal(err)
	}

	// 过滤账本保留名条目（本次及历史运行可能把state.json落在源目录里），避免把它当数据同步走
	filtered := files.Files[:0]
	total := int64(0)
	for _, f := range files.Files {
		if IsLedgerEntry(f) {
			log.Debugf("skip ledger entry %v", f.Path)
			continue
		}
		filtered = append(filtered, f)
		total += f.Size
	}
	files.Files, files.Total = filtered, total

	transfer.bar = bytesBar(files.Total, "transfer")
	log.Debugf("prepare to transfer %d files", len(files.Files))
	for i, f := range files.Files {
		f.ID = fmt.Sprintf("[%d/%d] %s", i+1, len(files.Files), f.ShortID())
		taskChan <- f
	}
	close(taskChan)
	wg.Wait()
	_ = transfer.bar.Close()

	// 生命周期收尾：整轮全部成功则删除账本，目录不留垃圾；有失败则保留给下轮续传/重试
	if failed > 0 {
		log.Warnf("%d file(s) failed this run, ledger kept for the next attempt", failed)
	} else {
		transfer.state.Cleanup()
	}

	fmt.Println()
}
