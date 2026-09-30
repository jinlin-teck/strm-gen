// Package app 把配置、Alist 客户端、STRM 执行器和 cron 调度组装在一起。
package app

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"gopkg.in/yaml.v3"

	"openlist-strm/internal/alist"
	"openlist-strm/internal/config"
	"openlist-strm/internal/strm"
)

// TaskStatus 是任务的运行时状态（仅存内存）。
type TaskStatus struct {
	Running   bool        `json:"running"`
	LastStart *time.Time  `json:"last_start,omitempty"`
	LastEnd   *time.Time  `json:"last_end,omitempty"`
	LastError string      `json:"last_error,omitempty"`
	Stats     *strm.Stats `json:"stats,omitempty"`
}

// App 是应用核心，供 HTTP 层调用。
type App struct {
	cfgPath string
	log     *slog.Logger

	mu     sync.RWMutex
	cfg    *config.Config
	runner *strm.Runner

	updateMu sync.Mutex // 串行化配置更新（落盘 + 热加载），防止并发 PUT 导致磁盘与内存配置不一致

	sched   *cron.Cron
	entries map[string]cron.EntryID

	baselines *baselineStore // only_new 任务的持久化基线

	statusMu sync.Mutex
	status   map[string]*TaskStatus
}

// New 加载配置并启动调度器。
func New(cfgPath string, log *slog.Logger) (*App, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, err
	}
	a := &App{
		cfgPath:   cfgPath,
		log:       log,
		sched:     cron.New(cron.WithSeconds()),
		entries:   map[string]cron.EntryID{},
		baselines: newBaselineStore(filepath.Join(filepath.Dir(cfgPath), "baselines"), log),
		status:    map[string]*TaskStatus{},
	}
	a.applyConfig(cfg)
	a.sched.Start()
	return a, nil
}

// applyConfig 用新配置重建客户端与调度（调用方须持有写锁或处于初始化阶段）。
func (a *App) applyConfig(cfg *config.Config) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg = cfg
	a.runner = strm.New(alist.New(cfg.Alist.BaseURL, cfg.Alist.Token, cfg.Alist.WaitTime, cfg.Alist.UserAgent))

	for _, id := range a.entries {
		a.sched.Remove(id)
	}
	a.entries = map[string]cron.EntryID{}
	for _, t := range cfg.Tasks {
		if t.Cron == "" || !t.IsEnabled() {
			continue
		}
		taskID := t.ID
		entryID, err := a.sched.AddFunc(t.Cron, func() {
			if _, err := a.RunTask(context.Background(), taskID); err != nil {
				a.log.Warn("定时任务执行失败", "task", taskID, "err", err)
			}
		})
		if err != nil {
			a.log.Error("cron 表达式非法，任务未注册", "task", t.ID, "cron", t.Cron, "err", err)
			continue
		}
		a.entries[t.ID] = entryID
		a.log.Info("注册定时任务", "task", t.ID, "cron", t.Cron)
	}

	keep := make(map[string]bool)
	for _, t := range cfg.Tasks {
		if t.OnlyNew {
			keep[t.ID] = true
		}
	}
	a.baselines.Prune(keep)
}

// baselineKey 计算基线配置指纹；影响扫描或产物映射的配置变化时，旧基线失效。
// 名称、调度、启用状态、并发数、执行策略及请求认证参数不影响基线，不纳入指纹。
func baselineKey(alistCfg config.AlistConfig, t config.TaskConfig) uint64 {
	t.Name = ""
	t.Cron = ""
	t.Enabled = nil
	t.Concurrency = 0
	t.Download.Concurrency = 0
	t.Overwrite = false
	t.SyncDelete = false
	alistCfg.WaitTime = 0
	alistCfg.Token = ""
	alistCfg.UserAgent = ""
	if t.Mode == config.ModePathReplace {
		encode := t.EncodeEnabled()
		t.URLEncode = &encode
	} else {
		t.URLPrefix = ""
		t.PrefixTo = ""
		t.URLEncode = nil
		t.WithSign = false
	}
	if t.Mode != config.ModeAlistURL {
		t.PublicURL = ""
	}

	// 规范化后缀列表与伴生下载配置，避免等价书写或无关开关差异导致指纹漂移。
	videoExts := append([]string(nil), t.Exts()...)
	sort.Strings(videoExts)
	t.VideoExts = videoExts

	dlMap := t.DownloadExts()
	dlExts := make([]string, 0, len(dlMap))
	for e := range dlMap {
		dlExts = append(dlExts, e)
	}
	sort.Strings(dlExts)
	t.Download = config.DownloadConfig{
		Enable:   len(dlExts) > 0,
		OtherExt: dlExts,
	}

	data, _ := yaml.Marshal(struct {
		Alist config.AlistConfig `yaml:"alist"`
		Task  config.TaskConfig  `yaml:"task"`
	}{alistCfg, t})
	h := fnv.New64a()
	_, _ = h.Write(data)
	return h.Sum64()
}

// Config 返回当前配置副本。注意是浅拷贝（与 live 配置共享底层切片），调用方只读使用，不得修改。
func (a *App) Config() config.Config {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return *a.cfg
}

// UpdateConfig 校验、落盘并热加载新配置。整体串行化，防止并发更新交错导致磁盘与内存配置不一致。
func (a *App) UpdateConfig(cfg *config.Config) error {
	a.updateMu.Lock()
	defer a.updateMu.Unlock()
	if err := config.Save(a.cfgPath, cfg); err != nil {
		return err
	}
	a.applyConfig(cfg)
	return nil
}

// NextRuns 返回各任务的下一次定时触发时间。
func (a *App) NextRuns() map[string]time.Time {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := map[string]time.Time{}
	for taskID, entryID := range a.entries {
		e := a.sched.Entry(entryID)
		if !e.Next.IsZero() {
			out[taskID] = e.Next
		}
	}
	return out
}

// RunTask 同步执行一次全量任务；同一任务并发执行会被拒绝。
// only_new 任务无有效基线快照时，本次仅建立基线，不生成任何文件。
func (a *App) RunTask(ctx context.Context, taskID string) (stats *strm.Stats, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.RLock()
	cfg := a.cfg
	runner := a.runner
	a.mu.RUnlock()

	t := cfg.Task(taskID)
	if t == nil {
		return nil, fmt.Errorf("任务 %q 不存在", taskID)
	}
	if !t.IsEnabled() {
		return nil, fmt.Errorf("任务 %q 已禁用", taskID)
	}
	task := *t

	a.statusMu.Lock()
	st := a.status[taskID]
	if st == nil {
		st = &TaskStatus{}
		a.status[taskID] = st
	}
	if st.Running {
		a.statusMu.Unlock()
		return nil, fmt.Errorf("任务 %q 正在运行中", taskID)
	}
	now := time.Now()
	st.Running = true
	st.LastStart = &now
	st.LastError = ""
	st.Stats = nil
	a.statusMu.Unlock()

	log := a.log.With("task", taskID)
	defer func() {
		a.statusMu.Lock()
		end := time.Now()
		st.Running = false
		st.LastEnd = &end
		if err != nil {
			st.LastError = err.Error()
		} else {
			st.Stats = stats
		}
		a.statusMu.Unlock()

		if err != nil {
			log.Error("任务失败", "err", err)
		} else if stats != nil {
			log.Info("任务完成", "scanned", stats.Scanned, "created", stats.Created,
				"skipped", stats.Skipped, "deleted", stats.Deleted, "downloaded", stats.Downloaded,
				"failed", stats.Failed, "baseline_skipped", stats.BaselineSkipped)
		}
	}()

	var baseline []string
	var key uint64
	if task.OnlyNew {
		key = baselineKey(cfg.Alist, task)
		if old, ok := a.baselines.Load(taskID, key); ok {
			baseline = old
		} else {
			entries, videos, err := runner.Snapshot(ctx, task)
			if err != nil {
				return nil, fmt.Errorf("建立基线快照失败: %w", err)
			}
			a.baselines.Save(taskID, key, entries)
			log.Info("已建立基线快照，后续仅处理新增/变化的文件", "files", len(entries), "videos", videos)
			return &strm.Stats{Scanned: videos}, nil
		}
	}
	log.Info("任务开始", "source", task.SourceDir, "target", task.TargetDir, "mode", task.Mode)
	stats, entries, err := runner.Run(ctx, task, baseline, log)
	if err != nil {
		return stats, err
	}
	if task.OnlyNew {
		if stats.Failed > 0 {
			log.Warn("任务存在失败项，基线暂不更新，失败文件将在下次运行时重试", "failed", stats.Failed)
		} else {
			a.baselines.Save(taskID, key, entries)
		}
	}
	return stats, nil
}

// Statuses 返回全部任务状态。
func (a *App) Statuses() map[string]TaskStatus {
	a.statusMu.Lock()
	defer a.statusMu.Unlock()
	out := make(map[string]TaskStatus, len(a.status))
	for k, v := range a.status {
		out[k] = *v
	}
	return out
}

// TestAlist 用给定连接参数探测服务器（验证令牌与连通性）。
func TestAlist(ctx context.Context, baseURL, token, userAgent string) error {
	c := alist.New(baseURL, token, 0, userAgent)
	_, err := c.Me(ctx)
	return err
}

// Close 停止调度器。
func (a *App) Close() {
	a.sched.Stop()
}
