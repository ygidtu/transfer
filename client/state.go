package client

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// stateVersion 状态文件的schema版本。读取到不识别的版本时整库作废、按全新开始，
// 后续字段演进请递增此值并保证旧代码遇到新版本号时的降级语义为"忽略账本"。
const stateVersion = 1

// StateFileEnv 可用环境变量覆盖状态文件位置（测试/特殊部署）
const StateFileEnv = "TRANSFER_STATE_PATH"

// LedgerFileName 账本文件名，同时是同步枚举时的保留名：
// Transfer.Start 按名字过滤它，防止账本把自己或历史运行留下的账本当数据传走。
const LedgerFileName = "state.json"

// RecordDone 表示源(按size+mtime签名)到目标的传输已完整完成并通过校验。
// （chunk级分片续传上线时会引入"partial/分片摘要"等新状态，届时递增stateVersion。）
const RecordDone = "done"

// FileRecord 单个文件的账本记录
type FileRecord struct {
	Status     string    `json:"status"`              // done（后续版本可能扩展）
	Src        string    `json:"src,omitempty"`       // 源标识，仅用于人工排查
	SrcSize    int64     `json:"srcSize"`             // 完成时的源大小
	SrcModUnix int64     `json:"srcMod,omitempty"`    // 源修改时间签名，0表示未知(此时不做快速跳过)
	DstSize    int64     `json:"dstSize"`             // 完成时的目标大小
	SrcMd5     string    `json:"srcMd5,omitempty"`    // 传输时源端计算出的校验值，便于事后比对
	UpdatedAt  time.Time `json:"updatedAt,omitempty"` // 最近一次状态变更时间
}

// State 状态文件的顶层结构
type State struct {
	Version int                   `json:"version"`
	Entries map[string]FileRecord `json:"entries"`
}

// transferKey 以"源=>目标"为键，同一账本内多条传输任务的记录互不冲突
func transferKey(src, dst *File) string {
	return fmt.Sprintf("%s:%s => %s:%s", src.Source(), src.Path, dst.Source(), dst.Path)
}

/*
StateStore 文件级传输账本。

位置策略（resolveStatePath），原则：绝不默认写入家目录或任何用户不可见的位置——
 1. TRANSFER_STATE_PATH 环境变量优先（测试/特殊部署）。
 2. 下载场景（目标是本地）：放在目标根目录下，与数据同生命周期、按任务天然隔离。
 3. 上传场景（源是本地、目标是远端）：放回输入(源)根目录下。账本键含"源=>目标"，
    同一目录对多个目标的记录互不冲突；由此sftp/ftp/s3等上传也具备续传与跳过能力。
 4. 两端都不是本地（remote→remote）时不记账，退回无账本的旧行为并告警一次。

设计约束：
- 所有读写在进程内以mutex串行化；落盘采用 tmp+rename 原子替换，中断不会留下半截JSON。
- Store为nil或加载失败时全部操作安全降级(no-op)，传输退回无账本的旧行为(仅告警)。
- 多个进程同时写同一份账本互不合并（后写覆盖先写）；不同目录天然隔离、可并发运行。
*/
type StateStore struct {
	mu    sync.Mutex
	path  string
	state *State
}

// Path 返回账本文件位置；nil store返回空串
func (s *StateStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

/*
resolveStatePath 计算账本路径：优先本地目标（下载），其次本地源（上传）。
两端均非本地时返回错误，由调用方降级为无账本运行。
*/
func resolveStatePath(src, dst *File) (string, error) {
	if p := os.Getenv(StateFileEnv); p != "" {
		return p, nil
	}

	// 下载场景：目标在本地（目标是具体文件时与传输落点一致，写到其所在目录）
	if dst != nil && dst.Source() == Local {
		root := dst.Path
		if dst.IsFile {
			root = filepath.Dir(dst.Path)
		}
		return filepath.Join(root, LedgerFileName), nil
	}

	// 上传场景：源在本地，账本放回输入侧
	if src != nil && src.Source() == Local {
		root := src.Path
		if src.IsFile {
			root = filepath.Dir(src.Path)
		}
		return filepath.Join(root, LedgerFileName), nil
	}

	return "", fmt.Errorf("neither source nor target is local; ledger disabled")
}

// NewStateStore 加载（或初始化）状态账本。
// 无适用位置时返回nil与原因，调用方应以nil store降级运行而不是中断传输。
func NewStateStore(src, dst *File) (*StateStore, error) {
	path, err := resolveStatePath(src, dst)
	if err != nil || path == "" {
		return nil, err
	}
	return newStateAt(path), nil
}

// IsLedgerEntry 判断一个待传输条目是否账本保留名（用于源枚举时过滤，含历史运行留下的账本）
func IsLedgerEntry(f *File) bool {
	if f == nil {
		return false
	}
	return filepath.Base(filepath.Clean(f.Path)) == LedgerFileName
}

func newStateAt(path string) *StateStore {
	s := &StateStore{path: path, state: &State{Version: stateVersion, Entries: map[string]FileRecord{}}}
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Warnf("state store: cannot read %s (%v), starting fresh", path, err)
		}
		return s
	}

	var loaded State
	if err := json.Unmarshal(data, &loaded); err != nil {
		log.Warnf("state store: %s is corrupt (%v), starting fresh", path, err)
		return s
	}
	if loaded.Version != stateVersion {
		log.Warnf("state store: unsupported version %d (expected %d), starting fresh", loaded.Version, stateVersion)
		return s
	}
	if loaded.Entries == nil {
		loaded.Entries = map[string]FileRecord{}
	}
	s.state = &loaded
	return s
}

// Get 查询某传输键的记录
func (s *StateStore) Get(key string) (FileRecord, bool) {
	if s == nil {
		return FileRecord{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.state.Entries[key]
	return rec, ok
}

// Set 写入/更新记录并立即原子落盘。失败只告警不中断传输（降级为无账本模式）。
func (s *StateStore) Set(key string, rec FileRecord) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	rec.UpdatedAt = time.Now().UTC()
	s.state.Entries[key] = rec
	if err := s.saveLocked(); err != nil {
		log.Warnf("state store: failed to persist %s (%v), continuing without durable state", s.path, err)
	}
}

// Cleanup 在整轮传输全部成功后删除账本文件（含可能的tmp残留），让目标/源目录回到干净状态。
// 生命周期语义：账本只在存在未完成工作时保留——中断或失败的下轮需要它做续传与跳过；
// 全部成功即无复用价值，按约定清理，不在用户数据目录留垃圾。删除失败只告警（降级为残留文件）。
func (s *StateStore) Cleanup() {
	if s == nil || s.path == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, p := range []string{s.path, s.path + ".tmp"} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Warnf("state store: failed to remove %s (%v)", p, err)
			return
		}
	}
	s.state.Entries = map[string]FileRecord{}
	log.Debugf("state ledger cleaned up after fully successful run: %s", s.path)
}

// saveLocked 原子落盘：同目录tmp写入+rename。调用方必须持有锁。
func (s *StateStore) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), os.ModePerm); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, os.ModePerm); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
