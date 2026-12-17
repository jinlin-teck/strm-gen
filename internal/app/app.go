// Package app 把配置、多数据源工厂、STRM 执行器和 cron 调度组装在一起。
package app

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"gopkg.in/yaml.v3"

	"strm-gen/internal/alist"
	"strm-gen/internal/config"
	"strm-gen/internal/source"
	"strm-gen/internal/strm"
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

	mu           sync.RWMutex
	cfg          *config.Config
	alistClient  *alist.Client
	cd2Throttler *source.Throttler
	dlHTTPClient *http.Client
	runner       *strm.Runner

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
		cfgPath:      cfgPath,
		log:          log,
		dlHTTPClient: &http.Client{Timeout: 10 * time.Minute},
		runner:       strm.New(),
		sched:        cron.New(cron.WithSeconds()),
		entries:      map[string]cron.EntryID{},
		baselines:    newBaselineStore(filepath.Join(filepath.Dir(cfgPath), "baselines"), log),
		status:       map[string]*TaskStatus{},
		ctx:          ctx,
		cancel:       cancel,
	}
	a.applyConfig(cfg)
	a.sched.Start()
	return a, nil
}

// applyConfig 用新配置重建客户端、限速器与调度。
func (a *App) applyConfig(cfg *config.Config) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg = cfg
	a.alistClient = alist.New(cfg.Alist.BaseURL, cfg.Alist.Token, cfg.Alist.WaitTime, cfg.Alist.UserAgent)
	a.cd2Throttler = source.NewThrottler(cfg.CD2.WaitTime)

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
		a.log.Info("注册定时任务", "task", t.ID, "source_type", t.EffectiveSourceType(), "cron", t.Cron)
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

func buildSource(
	alistClient *alist.Client,
	cd2Throttler *source.Throttler,
	dlClient *http.Client,
	cd2Cfg config.CD2Config,
	task config.TaskConfig,
	log *slog.Logger,
) (source.Source, error) {
	switch task.EffectiveSourceType() {
	case config.SourceOpenList:
		return source.NewOpenListSource(alistClient, dlClient, task, log), nil
	case config.SourceTree115:
		return source.NewTree115Source(cd2Cfg, cd2Throttler, dlClient, task, log), nil
	case config.SourceLocalFS:
		return source.NewLocalFSSource(task, log), nil
	default:
		return nil, fmt.Errorf("未知数据源类型 %q", task.SourceType)
	}
}

// baselineKey 计算多数据源基线配置指纹；仅纳入影响扫描范围或产物映射的字段。
// 名称、cron、启用状态、并发数、覆盖/删除策略、认证凭据、UA、限速、哨兵文件与符号链接开关不纳入指纹。
func baselineKey(alistCfg config.AlistConfig, cd2Cfg config.CD2Config, t config.TaskConfig) uint64 {
	return baselineKeyForVersion(alistCfg, cd2Cfg, t, false)
}

func baselineKeyForVersion(alistCfg config.AlistConfig, cd2Cfg config.CD2Config, t config.TaskConfig, legacyOpenList bool) uint64 {
	srcType := t.EffectiveSourceType()
	t.SourceType = srcType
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
	t.MinVideosForDelete = 0
	t.SentinelFile = ""
	t.SkipSymlinks = nil
	alistCfg.WaitTime = 0
	alistCfg.Token = ""
	alistCfg.UserAgent = ""
	cd2Cfg.Username = ""
	cd2Cfg.Password = ""
	cd2Cfg.WaitTime = 0

	switch srcType {
	case config.SourceOpenList:
		cd2Cfg = config.CD2Config{}
		alistCfg.BaseURL = config.NormalizeBaseURL(alistCfg.BaseURL)
		t.SourceDir = strings.TrimSpace(t.SourceDir)
		if strings.HasPrefix(t.SourceDir, "/") {
			t.SourceDir = path.Clean(t.SourceDir)
		}
		t.TreeFile = ""
		t.MountRoot = ""
		t.WebDAVPrefix = ""
		t.EmbedAuth = false
		t.HTTPPrefix = ""
		if t.Mode == "" {
			t.Mode = config.ModeAlistURL
		}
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

	case config.SourceTree115:
		alistCfg = config.AlistConfig{}
		t.TreeFile = strings.TrimSpace(t.TreeFile)
		t.SourceDir = strings.TrimSpace(t.SourceDir)
		if strings.HasPrefix(t.SourceDir, "/") {
			t.SourceDir = path.Clean(t.SourceDir)
		}
		t.MountRoot = strings.TrimSpace(t.MountRoot)
		if t.MountRoot != "" {
			t.MountRoot = filepath.Clean(t.MountRoot)
		}
		t.URLPrefix = ""
		t.PrefixTo = ""
		t.WithSign = false
		t.HTTPPrefix = ""
		if t.Mode == "" {
			t.Mode = config.ModeCD2WebDAV
		}
		if t.Mode == config.ModeCD2WebDAV {
			cd2Cfg.WebDAVURL = config.NormalizeBaseURL(cd2Cfg.WebDAVURL)
			t.PublicURL = strings.TrimRight(strings.TrimSpace(t.PublicURL), "/")
			t.WebDAVPrefix = strings.TrimSpace(t.WebDAVPrefix)
			if strings.HasPrefix(t.WebDAVPrefix, "/") {
				t.WebDAVPrefix = path.Clean(t.WebDAVPrefix)
			}
			encode := t.EncodeEnabled()
			t.URLEncode = &encode
		} else {
			cd2Cfg = config.CD2Config{}
			t.PublicURL = ""
			t.WebDAVPrefix = ""
			t.EmbedAuth = false
			t.URLEncode = nil
		}

	case config.SourceLocalFS:
		alistCfg = config.AlistConfig{}
		cd2Cfg = config.CD2Config{}
		t.SourceDir = strings.TrimSpace(t.SourceDir)
		if t.SourceDir != "" {
			t.SourceDir = filepath.Clean(t.SourceDir)
		}
		t.TreeFile = ""
		t.MountRoot = ""
		t.WebDAVPrefix = ""
		t.EmbedAuth = false
		t.PublicURL = ""
		t.URLPrefix = ""
		t.WithSign = false
		if t.Mode == "" {
			t.Mode = config.ModeHTTPURL
		}
		if t.Mode == config.ModeHTTPURL {
			t.HTTPPrefix = strings.TrimRight(strings.TrimSpace(t.HTTPPrefix), "/")
			t.PrefixTo = ""
			encode := t.EncodeEnabled()
			t.URLEncode = &encode
		} else {
			t.HTTPPrefix = ""
			t.URLEncode = nil
		}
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

	var payload any = struct {
		Alist config.AlistConfig `yaml:"alist"`
		CD2   config.CD2Config   `yaml:"cd2"`
		Task  config.TaskConfig  `yaml:"task"`
	}{alistCfg, cd2Cfg, t}
	if legacyOpenList {
		// v2 的 YAML 字段顺序和空值也参与哈希，保留原始结构以兼容旧快照。
		type legacyTask struct {
			ID          string                `yaml:"id"`
			Name        string                `yaml:"name"`
			Enabled     *bool                 `yaml:"enabled"`
			Cron        string                `yaml:"cron"`
			SourceDir   string                `yaml:"source_dir"`
			TargetDir   string                `yaml:"target_dir"`
			Mode        string                `yaml:"mode"`
			PublicURL   string                `yaml:"public_url"`
			URLPrefix   string                `yaml:"url_prefix"`
			PrefixTo    string                `yaml:"prefix_to"`
			URLEncode   *bool                 `yaml:"url_encode"`
			WithSign    bool                  `yaml:"with_sign"`
			Overwrite   bool                  `yaml:"overwrite"`
			Concurrency int                   `yaml:"concurrency"`
			VideoExts   []string              `yaml:"video_exts"`
			SyncDelete  bool                  `yaml:"sync_delete"`
			OnlyNew     bool                  `yaml:"only_new"`
			Download    config.DownloadConfig `yaml:"download"`
		}
		payload = struct {
			Alist config.AlistConfig `yaml:"alist"`
			Task  legacyTask         `yaml:"task"`
		}{Alist: alistCfg, Task: legacyTask{
			ID: t.ID, SourceDir: t.SourceDir, TargetDir: t.TargetDir, Mode: t.Mode,
			PublicURL: t.PublicURL, URLPrefix: t.URLPrefix, PrefixTo: t.PrefixTo,
			URLEncode: t.URLEncode, WithSign: t.WithSign, VideoExts: t.VideoExts,
			OnlyNew: t.OnlyNew, Download: t.Download,
		}}
	}
	data, _ := yaml.Marshal(payload)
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

func copyBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneAuthConfig(a config.AuthConfig) config.AuthConfig {
	a.Enabled = copyBoolPtr(a.Enabled)
	return a
}

func (a *App) cloneConfigLocked() config.Config {
	cp := *a.cfg
	cp.Server.Auth = cloneAuthConfig(a.cfg.Server.Auth)
	cp.Tasks = make([]config.TaskConfig, len(a.cfg.Tasks))
	for i, t := range a.cfg.Tasks {
		t.Enabled = copyBoolPtr(t.Enabled)
		t.URLEncode = copyBoolPtr(t.URLEncode)
		t.SkipSymlinks = copyBoolPtr(t.SkipSymlinks)
		if len(t.VideoExts) > 0 {
			t.VideoExts = append([]string(nil), t.VideoExts...)
		}
		if len(t.Download.OtherExt) > 0 {
			t.Download.OtherExt = append([]string(nil), t.Download.OtherExt...)
		}
		cp.Tasks[i] = t
	}
	return cp
}

// UpdateConfig 校验、落盘并热加载新配置；完整保留现有认证配置，防止普通配置接口覆盖或绕过认证策略。
func (a *App) UpdateConfig(cfg *config.Config) error {
	a.updateMu.Lock()
	defer a.updateMu.Unlock()

	a.mu.RLock()
	preservedAuth := cloneAuthConfig(a.cfg.Server.Auth)
	a.mu.RUnlock()
	cfg.Server.Auth = preservedAuth

	if err := config.Save(a.cfgPath, cfg); err != nil {
		return err
	}
	a.applyConfig(cfg)
	return nil
}

// UpdateAuthConfig 原子修改 server.auth 配置并持久化热加载。
func (a *App) UpdateAuthConfig(mutator func(*config.AuthConfig) error) error {
	a.updateMu.Lock()
	defer a.updateMu.Unlock()

	a.mu.RLock()
	next := a.cloneConfigLocked()
	a.mu.RUnlock()

	if err := mutator(&next.Server.Auth); err != nil {
		return err
	}
	if err := config.Save(a.cfgPath, &next); err != nil {
		return err
	}
	a.applyConfig(&next)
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

type preparedRun struct {
	alistCfg     config.AlistConfig
	cd2Cfg       config.CD2Config
	task         config.TaskConfig
	alistClient  *alist.Client
	cd2Throttler *source.Throttler
	dlClient     *http.Client
	runner       *strm.Runner
	status       *TaskStatus
}

// prepareTask 同步校验任务状态并原子占位 Running=true 与 wg.Add(1)，防止并发触发 TOCTOU 或与 Close 竞态。
func (a *App) prepareTask(taskID string) (preparedRun, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed {
		return preparedRun{}, context.Canceled
	}
	t := a.cfg.Task(taskID)
	if t == nil {
		return preparedRun{}, fmt.Errorf("%w: %q", ErrTaskNotFound, taskID)
	}
	if !t.IsEnabled() {
		return preparedRun{}, fmt.Errorf("%w: %q", ErrTaskDisabled, taskID)
	}

	a.statusMu.Lock()
	st := a.status[taskID]
	if st == nil {
		st = &TaskStatus{}
		a.status[taskID] = st
	}
	if st.Running {
		a.statusMu.Unlock()
		return preparedRun{}, fmt.Errorf("%w: %q", ErrTaskRunning, taskID)
	}
	now := time.Now()
	st.Running = true
	st.LastStart = &now
	st.LastError = ""
	st.Stats = nil
	a.statusMu.Unlock()

	a.wg.Add(1)
	return preparedRun{
		alistCfg:     a.cfg.Alist,
		cd2Cfg:       a.cfg.CD2,
		task:         *t,
		alistClient:  a.alistClient,
		cd2Throttler: a.cd2Throttler,
		dlClient:     a.dlHTTPClient,
		runner:       a.runner,
		status:       st,
	}, nil
}

// saveBaselineIfCurrent 在持读锁下校验当前配置仍启用 only_new 且指纹未漂移后再落盘基线，
// 防止热加载删除或关闭 only_new 期间由在途任务把已作废的基线重新写回磁盘。
func (a *App) saveBaselineIfCurrent(taskID string, key uint64, entries []string) error {
	a.mu.RLock()
	defer a.mu.RUnlock()
	cur := a.cfg.Task(taskID)
	if cur == nil || !cur.OnlyNew || baselineKey(a.cfg.Alist, a.cfg.CD2, *cur) != key {
		return nil
	}
	return a.baselines.Save(taskID, key, entries)
}

func (a *App) executeTask(ctx context.Context, prep preparedRun) (stats *strm.Stats, err error) {
	defer a.wg.Done()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopCancel := context.AfterFunc(a.ctx, cancel)
	defer stopCancel()

	log := a.log.With("task", prep.task.ID, "source_type", prep.task.EffectiveSourceType())
	defer func() {
		a.statusMu.Lock()
		end := time.Now()
		prep.status.Running = false
		prep.status.LastEnd = &end
		if err != nil {
			prep.status.LastError = err.Error()
		} else {
			prep.status.Stats = stats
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

	src, err := buildSource(prep.alistClient, prep.cd2Throttler, prep.dlClient, prep.cd2Cfg, prep.task, log)
	if err != nil {
		return nil, err
	}

	var baseline []string
	var key uint64
	if prep.task.OnlyNew {
		key = baselineKey(prep.alistCfg, prep.cd2Cfg, prep.task)
		keys := []uint64{key}
		if prep.task.EffectiveSourceType() == config.SourceOpenList {
			keys = append(keys, baselineKeyForVersion(prep.alistCfg, prep.cd2Cfg, prep.task, true))
		}
		if old, ok := a.baselines.Load(prep.task.ID, keys...); ok {
			baseline = old
		} else {
			entries, videos, err := prep.runner.Snapshot(runCtx, src, prep.task)
			if err != nil {
				return nil, fmt.Errorf("建立基线快照失败: %w", err)
			}
			if err := a.saveBaselineIfCurrent(prep.task.ID, key, entries); err != nil {
				return nil, fmt.Errorf("保存基线快照失败: %w", err)
			}
			log.Info("已建立基线快照，后续仅处理新增/变化的文件", "files", len(entries), "videos", videos)
			return &strm.Stats{Scanned: videos}, nil
		}
	}
	log.Info("任务开始", "source", prep.task.SourceDir, "target", prep.task.TargetDir, "mode", prep.task.Mode)
	stats, entries, err := prep.runner.Run(runCtx, src, prep.task, baseline, log)
	if err != nil {
		return stats, err
	}
	if prep.task.OnlyNew {
		if stats.Failed > 0 {
			log.Warn("任务存在失败项，基线暂不更新，失败文件将在下次运行时重试", "failed", stats.Failed)
		} else if err := a.saveBaselineIfCurrent(prep.task.ID, key, entries); err != nil {
			return stats, fmt.Errorf("更新基线快照失败: %w", err)
		}
	}
	return stats, nil
}

// StartTask 同步占位并异步启动一次全量任务，供 HTTP 手动触发使用。
func (a *App) StartTask(taskID string) error {
	prep, err := a.prepareTask(taskID)
	if err != nil {
		return err
	}
	go func() {
		if _, err := a.executeTask(a.ctx, prep); err != nil {
			a.log.Warn("手动触发任务结束", "task", taskID, "err", err)
		}
	}()
	return nil
}

// RunTask 同步执行一次全量任务；同一任务并发执行会被拒绝。
func (a *App) RunTask(ctx context.Context, taskID string) (*strm.Stats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prep, err := a.prepareTask(taskID)
	if err != nil {
		return nil, err
	}
	return a.executeTask(ctx, prep)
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

// SourceTestRequest 描述统一源连通性测试请求参数。
type SourceTestRequest struct {
	SourceType   string `json:"source_type"`
	Mode         string `json:"mode"`
	BaseURL      string `json:"base_url"`
	Token        string `json:"token"`
	UserAgent    string `json:"user_agent"`
	WebDAVURL    string `json:"webdav_url"`
	Username     string `json:"username"`
	Password     string `json:"password"`
	WebDAVPrefix string `json:"webdav_prefix"`
	PublicURL    string `json:"public_url"`
	TreeFile     string `json:"tree_file"`
	MountRoot    string `json:"mount_root"`
	SourceDir    string `json:"source_dir"`
	SentinelFile string `json:"sentinel_file"`
}

// SourceTestResult 返回源探测诊断结果。
type SourceTestResult struct {
	Status  string         `json:"status"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// TestSource 探测任意数据源连通性或挂载/目录树可用性，不写入任何状态。
func TestSource(ctx context.Context, req SourceTestRequest) (*SourceTestResult, error) {
	switch strings.TrimSpace(req.SourceType) {
	case "", config.SourceOpenList:
		baseURL := config.NormalizeBaseURL(req.BaseURL)
		if baseURL == "" {
			return nil, fmt.Errorf("base_url 不能为空")
		}
		if u, err := url.Parse(baseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("base_url 非法，必须为有效的 http(s) 地址")
		}
		token := strings.TrimSpace(req.Token)
		if token == "" {
			return nil, fmt.Errorf("token 不能为空")
		}
		c := alist.New(baseURL, token, 0, strings.TrimSpace(req.UserAgent))
		bp, err := c.Me(ctx)
		if err != nil {
			return nil, err
		}
		details := map[string]any{"base_path": bp}
		msg := "OpenList 连接成功"
		if dir := strings.TrimSpace(req.SourceDir); dir != "" {
			if !strings.HasPrefix(dir, "/") {
				return nil, fmt.Errorf("source_dir %q 必须以 / 开头", dir)
			}
			cleanDir := path.Clean(dir)
			items, err := c.List(ctx, cleanDir, false)
			if err != nil {
				return nil, fmt.Errorf("OpenList 账号认证成功，但源目录 %s 探测失败: %w", cleanDir, err)
			}
			details["dir_entries"] = len(items)
			msg = fmt.Sprintf("OpenList 连接成功，源目录 %s 一级条目 %d 个", cleanDir, len(items))
		}
		return &SourceTestResult{
			Status:  "ok",
			Message: msg,
			Details: details,
		}, nil

	case "cd2":
		statusCode, err := testWebDAVEndpoint(ctx, req.WebDAVURL, req.Username, req.Password)
		if err != nil {
			return nil, err
		}
		return &SourceTestResult{
			Status:  "ok",
			Message: fmt.Sprintf("CD2 WebDAV 可达 (HTTP %d)", statusCode),
			Details: map[string]any{"http_status": statusCode},
		}, nil

	case config.SourceTree115:
		dir := strings.TrimSpace(req.SourceDir)
		if !strings.HasPrefix(dir, "/") {
			return nil, fmt.Errorf("source_dir 必须为以 / 开头的树内路径")
		}
		p, fi, count, err := source.ProbeTreeFile(ctx, req.TreeFile, dir)
		if err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, fmt.Errorf("目录树中 %s 下没有可扫描条目", path.Clean(dir))
		}
		details := map[string]any{
			"matched_file": p,
			"size":         fi.Size(),
			"mod_time":     fi.ModTime().Format(time.RFC3339),
			"tree_entries": count,
		}
		msg := fmt.Sprintf("已匹配目录树 %s，%s 下有 %d 个可扫描条目", filepath.Base(p), path.Clean(dir), count)
		if mr := strings.TrimSpace(req.MountRoot); mr != "" {
			mfi, err := os.Stat(mr)
			if err != nil || !mfi.IsDir() {
				return nil, fmt.Errorf("目录树可用，但 mount_root %q 不可读或不是目录", mr)
			}
			details["mount_root_ok"] = true
		}
		if req.Mode == config.ModeCD2WebDAV {
			target := strings.TrimSpace(req.PublicURL)
			u, p := req.Username, req.Password
			if target == "" {
				target = strings.TrimSpace(req.WebDAVURL)
			} else if !source.SameOriginURL(target, req.WebDAVURL) {
				// 自定义 public_url 若与全局 cd2.webdav_url 不同源，不自动发送全局 Basic Auth 凭据。
				u, p = "", ""
			}
			if target == "" {
				return nil, fmt.Errorf("请配置 cd2.webdav_url 或任务的 public_url")
			}
			probeURL := config.NormalizeBaseURL(target)
			if strings.HasPrefix(req.WebDAVPrefix, "/") {
				probeURL += source.EncodePathSegments(path.Clean(req.WebDAVPrefix))
			}
			code, err := testWebDAVEndpoint(ctx, probeURL, u, p)
			if err != nil {
				return nil, fmt.Errorf("目录树可用，但 WebDAV 探测失败: %w", err)
			}
			details["webdav_http_status"] = code
			msg += fmt.Sprintf("；WebDAV 可达 (HTTP %d)", code)
		}
		return &SourceTestResult{
			Status:  "ok",
			Message: msg,
			Details: details,
		}, nil

	case config.SourceLocalFS:
		dir := strings.TrimSpace(req.SourceDir)
		if dir == "" || !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("source_dir 必须为本地绝对路径")
		}
		mount := source.DetectMountInfo(dir)
		fi, err := os.Stat(dir)
		if err != nil {
			if source.IsRemoteStaleError(mount.Remote, err) {
				return nil, fmt.Errorf("网络挂载 %s 已失效: %w", dir, err)
			}
			return nil, fmt.Errorf("源目录 %s 不存在或不可读: %w", dir, err)
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("源路径 %s 不是目录", dir)
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			if source.IsRemoteStaleError(mount.Remote, err) {
				return nil, fmt.Errorf("网络挂载 %s 已失效: %w", dir, err)
			}
			return nil, fmt.Errorf("读取目录 %s 失败: %w", dir, err)
		}
		details := map[string]any{
			"top_entries":         len(ents),
			"sentinel_configured": false,
			"mount_type":          string(mount.Kind),
			"mount_remote":        mount.Remote,
		}
		if sf := strings.TrimSpace(req.SentinelFile); sf != "" {
			if _, err := os.Stat(sf); err != nil {
				if source.IsRemoteStaleError(mount.Remote, err) {
					return nil, fmt.Errorf("网络挂载 %s 已失效（哨兵 %s）: %w", dir, sf, err)
				}
				return nil, fmt.Errorf("哨兵文件缺失 (%s)，疑似挂载未就绪: %w", sf, err)
			}
			details["sentinel_configured"] = true
			details["sentinel_ok"] = true
		} else if len(ents) == 0 {
			return nil, fmt.Errorf("目录 %s 当前为空，疑似 NFS/SMB 未挂载", dir)
		}
		return &SourceTestResult{
			Status:  "ok",
			Message: fmt.Sprintf("目录可读，一级条目 %d 个，挂载类型：%s", len(ents), mount.String()),
			Details: details,
		}, nil

	default:
		return nil, fmt.Errorf("不支持的 source_type: %q", req.SourceType)
	}
}

func testWebDAVEndpoint(ctx context.Context, rawURL, username, password string) (int, error) {
	norm := config.NormalizeBaseURL(rawURL)
	if norm == "" {
		return 0, fmt.Errorf("webdav_url 不能为空")
	}
	u, err := url.Parse(norm)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return 0, fmt.Errorf("webdav_url 非法，必须为有效的 http(s) 地址")
	}
	hc := &http.Client{Timeout: 10 * time.Second}
	tryMethod := func(method string) (int, error) {
		req, err := http.NewRequestWithContext(ctx, method, norm, nil)
		if err != nil {
			return 0, source.SanitizeURLError(err)
		}
		if method == "PROPFIND" {
			req.Header.Set("Depth", "0")
		}
		if username != "" {
			req.SetBasicAuth(username, password)
		}
		resp, err := hc.Do(req)
		if err != nil {
			return 0, source.SanitizeURLError(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}

	code, err := tryMethod("PROPFIND")
	if err != nil {
		return 0, err
	}
	if code == http.StatusMethodNotAllowed {
		code, err = tryMethod(http.MethodOptions)
		if err != nil {
			return 0, err
		}
	}
	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		return code, fmt.Errorf("WebDAV 鉴权失败 (HTTP %d)", code)
	}
	if code >= 400 {
		return code, fmt.Errorf("WebDAV 返回错误状态 (HTTP %d)", code)
	}
	return code, nil
}

// TestAlist 用给定连接参数探测 OpenList 服务器（验证令牌与连通性）。
func TestAlist(ctx context.Context, baseURL, token, userAgent string) error {
	_, err := TestSource(ctx, SourceTestRequest{
		SourceType: config.SourceOpenList,
		BaseURL:    baseURL,
		Token:      token,
		UserAgent:  userAgent,
	})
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
