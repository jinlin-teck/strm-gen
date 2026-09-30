package app

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// baselineFile 是单个 only_new 任务持久化的基线快照。
// Key 为基线配置指纹（baselineKey），配置变更后旧快照自动作废。
type baselineFile struct {
	Key     uint64   `json:"key"`
	Entries []string `json:"entries"` // 排序的 "路径:大小" 条目
}

// baselineStore 管理 only_new 任务的基线文件（与 config.yaml 同目录的 baselines/ 下）。
type baselineStore struct {
	dir string
	log *slog.Logger

	mu sync.Mutex
}

func newBaselineStore(dir string, log *slog.Logger) *baselineStore {
	return &baselineStore{dir: dir, log: log}
}

// path 返回任务快照文件路径；taskID 越出快照目录（含路径分隔符等）时返回 false，
// 调用方按「无快照」降级处理。
func (s *baselineStore) path(taskID string) (string, bool) {
	p := filepath.Join(s.dir, taskID+".json")
	if filepath.Dir(p) != filepath.Clean(s.dir) {
		return "", false
	}
	return p, true
}

// Load 读取任务快照；文件不存在、损坏、taskID 非法或 key 不匹配时返回 false。
func (s *baselineStore) Load(taskID string, key uint64) ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.path(taskID)
	if !ok {
		return nil, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	var f baselineFile
	if err := json.Unmarshal(raw, &f); err != nil {
		s.log.Warn("基线快照文件损坏，已忽略", "path", p, "err", err)
		return nil, false
	}
	if f.Key != key {
		return nil, false
	}
	if f.Entries == nil {
		f.Entries = []string{}
	}
	return f.Entries, true
}

// Save 写入任务快照（临时文件 + rename 原子写）。
func (s *baselineStore) Save(taskID string, key uint64, entries []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.path(taskID)
	if !ok {
		s.log.Warn("任务 ID 无法映射为快照文件名，快照未保存", "task", taskID)
		return
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		s.log.Warn("创建快照目录失败", "dir", s.dir, "err", err)
		return
	}
	if entries == nil {
		entries = []string{}
	}
	raw, err := json.Marshal(baselineFile{Key: key, Entries: entries})
	if err != nil {
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		_ = os.Remove(tmp)
		s.log.Warn("写入基线快照文件失败", "path", p, "err", err)
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		s.log.Warn("写入基线快照文件失败", "path", p, "err", err)
	}
}

// Prune 移除不在 keep 集合中的任务快照（如任务被删除、关闭 only_new）。
func (s *baselineStore) Prune(keep map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		return // 目录不存在属正常（尚无快照）
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		taskID := strings.TrimSuffix(e.Name(), ".json")
		if keep[taskID] {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, e.Name())); err != nil {
			s.log.Warn("清理基线快照文件失败", "name", e.Name(), "err", err)
		}
	}
}
