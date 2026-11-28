// Package app 把配置、Alist 客户端、STRM 执行器和 cron 调度组装在一起。
package app

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"gopkg.in/yaml.v3"

	"openlist-strm/internal/alist"
	"openlist-strm/internal/config"
	"openlist-strm/internal/strm"
)

// 供 HTTP 层映射状态码的任务控制哨兵错误。
var (
	ErrTaskNotFound = errors.New("任务不存在")
	ErrTaskDisabled = errors.New("任务已禁用")
	ErrTaskRunning  = errors.New("任务正在运行中")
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

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed bool
}

// New 加载配置并启动调度器。
func New(cfgPath string, log *slog.Logger) (*App, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &App{
		cfgPath:   cfgPath,
		log:       log,
		sched:     cron.New(cron.WithSeconds()),
		entries:   map[string]cron.EntryID{},
		baselines: newBaselineStore(filepath.Join(filepath.Dir(cfgPath), "baselines"), log),
		status:    map[string]*TaskStatus{},
		ctx:       ctx,
		cancel:    cancel,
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
			if _, err := a.RunTask(a.ctx, taskID); err != nil {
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

	keepBaseline := make(map[string]bool)
	keepStatus := make(map[string]bool, len(cfg.Tasks))
	for _, t := range cfg.Tasks {
		keepStatus[t.ID] = true
		if t.OnlyNew {
			keepBaseline[t.ID] = true
		}
	}
	a.baselines.Prune(keepBaseline)

	a.statusMu.Lock()
	for id, st := range a.status {
		if !keepStatus[id] && !st.Running {
			delete(a.status, id)
		}
	}
	a.statusMu.Unlock()
}

// baselineKey 计算基线配置指纹；影响扫描或产物映射的配置变化时，旧基线失效。
// 名称、调度、启用状态、并发数、执行策略及请求认证参数不影响基线，不纳入指纹。
func baselineKey(alistCfg config.AlistConfig, t config.TaskConfig) uint64 {
	alistCfg.BaseURL = config.NormalizeBaseURL(alistCfg.BaseURL)
	t.SourceDir = strings.TrimSpace(t.SourceDir)
	if strings.HasPrefix(t.SourceDir, "/") {
		t.SourceDir = path.Clean(t.SourceDir)
	}
	t.TargetDir = strings.TrimSpace(t.TargetDir)
	if t.TargetDir != "" {
		t.TargetDir = filepath.Clean(t.TargetDir)
	}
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
	} else {
		t.PublicURL = strings.TrimRight(strings.TrimSpace(t.PublicURL), "/")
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

// prepareTask 同步校验任务状态并原子占位 Running=true 与 wg.Add(1)，防止并发触发 TOCTOU 或与 Close 竞态。
func (a *App) prepareTask(taskID string) (config.AlistConfig, config.TaskConfig, *strm.Runner, *TaskStatus, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed {
		return config.AlistConfig{}, config.TaskConfig{}, nil, nil, context.Canceled
	}
	t := a.cfg.Task(taskID)
	if t == nil {
		return config.AlistConfig{}, config.TaskConfig{}, nil, nil, fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
	}
	if !t.IsEnabled() {
		return config.AlistConfig{}, config.TaskConfig{}, nil, nil, fmt.Errorf("%w: %q", ErrTaskDisabled, taskID)
	}

	a.statusMu.Lock()
	st := a.status[taskID]
	if st == nil {
		st = &TaskStatus{}
		a.status[taskID] = st
	}
	if st.Running {
		a.statusMu.Unlock()
		return config.AlistConfig{}, config.TaskConfig{}, nil, nil, fmt.Errorf("%w: %q", ErrTaskRunning, taskID)
	}
	now := time.Now()
	st.Running = true
	st.LastStart = &now
	st.LastError = ""
	st.Stats = nil
	a.statusMu.Unlock()

	a.wg.Add(1)
	return a.cfg.Alist, *t, a.runner, st, nil
}

// saveBaselineIfCurrent 在持读锁下校验当前配置仍启用 only_new 且指纹未漂移后再落盘基线，
// 防止热加载删除或关闭 only_new 期间由在途任务把已作废的基线重新写回磁盘。
func (a *App) saveBaselineIfCurrent(taskID string, key uint64, entries []string) error {
	a.mu.RLock()
	defer a.mu.RUnlock()
	cur := a.cfg.Task(taskID)
	if cur == nil || !cur.OnlyNew || baselineKey(a.cfg.Alist, *cur) != key {
		return nil
	}
	return a.baselines.Save(taskID, key, entries)
}

func (a *App) executeTask(ctx context.Context, alistCfg config.AlistConfig, task config.TaskConfig, runner *strm.Runner, st *TaskStatus) (stats *strm.Stats, err error) {
	defer a.wg.Done()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopCancel := context.AfterFunc(a.ctx, cancel)
	defer stopCancel()

	log := a.log.With("task", task.ID)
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
		key = baselineKey(alistCfg, task)
		if old, ok := a.baselines.Load(task.ID, key); ok {
			baseline = old
		} else {
			entries, videos, err := runner.Snapshot(runCtx, task)
			if err != nil {
				return nil, fmt.Errorf("建立基线快照失败: %w", err)
			}
			if err := a.saveBaselineIfCurrent(task.ID, key, entries); err != nil {
				return nil, fmt.Errorf("保存基线快照失败: %w", err)
			}
			log.Info("已建立基线快照，后续仅处理新增/变化的文件", "files", len(entries), "videos", videos)
			return &strm.Stats{Scanned: videos}, nil
		}
	}
	log.Info("任务开始", "source", task.SourceDir, "target", task.TargetDir, "mode", task.Mode)
	stats, entries, err := runner.Run(runCtx, task, baseline, log)
	if err != nil {
		return stats, err
	}
	if task.OnlyNew {
		if stats.Failed > 0 {
			log.Warn("任务存在失败项，基线暂不更新，失败文件将在下次运行时重试", "failed", stats.Failed)
		} else if err := a.saveBaselineIfCurrent(task.ID, key, entries); err != nil {
			return stats, fmt.Errorf("更新基线快照失败: %w", err)
		}
	}
	return stats, nil
}

// StartTask 同步占位并异步启动一次全量任务，供 HTTP 手动触发使用。
func (a *App) StartTask(taskID string) error {
	alistCfg, task, runner, st, err := a.prepareTask(taskID)
	if err != nil {
		return err
	}
	go func() {
		if _, err := a.executeTask(a.ctx, alistCfg, task, runner, st); err != nil {
			a.log.Warn("手动触发任务结束", "task", taskID, "err", err)
		}
	}()
	return nil
}

// RunTask 同步执行一次全量任务；同一任务并发执行会被拒绝。
// only_new 任务无有效基线快照时，本次仅建立基线，不生成任何文件。
func (a *App) RunTask(ctx context.Context, taskID string) (*strm.Stats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	alistCfg, task, runner, st, err := a.prepareTask(taskID)
	if err != nil {
		return nil, err
	}
	return a.executeTask(ctx, alistCfg, task, runner, st)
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

// Close 停止调度器，取消并等待全部在途任务收敛退出。
func (a *App) Close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	a.mu.Unlock()

	a.cancel()
	<-a.sched.Stop().Done()
	a.wg.Wait()
}
