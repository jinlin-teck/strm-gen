// Package app 把配置、多数据源工厂、STRM 执行器和 cron 调度组装在一起。
package app

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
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
		dlHTTPClient: source.NewHTTPClient(10 * time.Minute),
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

// applyConfig 用新配置重建客户端与调度。
func (a *App) applyConfig(cfg *config.Config) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg = cfg
	a.alistClient = alist.New(cfg.Alist.BaseURL, cfg.Alist.Token, cfg.Alist.WaitTime, cfg.Alist.UserAgent)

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
	dlClient *http.Client,
	task config.TaskConfig,
	log *slog.Logger,
) (source.Source, error) {
	switch task.EffectiveSourceType() {
	case config.SourceOpenList:
		return source.NewOpenListSource(alistClient, dlClient, task, log), nil
	case config.SourceTree115:
		var olClient *alist.Client
		if config.IsOpenListTreeFile(task.TreeFile) {
			olClient = alistClient
		}
		return source.NewTree115Source(olClient, dlClient, task), nil
	case config.SourceLocalFS:
		return source.NewLocalFSSource(task, log), nil
	default:
		return nil, fmt.Errorf("未知数据源类型 %q", task.SourceType)
	}
}

type baselineKeyVersion int

const (
	baselineKeyCurrent baselineKeyVersion = iota
	baselineKeyV3OpenList
	baselineKeyV2OpenList
)

// baselineKey 计算多数据源基线配置指纹；仅纳入影响扫描范围或产物映射的字段。
// 名称、cron、启用状态、并发数、覆盖/删除策略、认证凭据、UA、限速、哨兵文件与符号链接开关不纳入指纹。
func baselineKey(alistCfg config.AlistConfig, t config.TaskConfig) uint64 {
	return baselineKeyForVersion(alistCfg, t, baselineKeyCurrent)
}

func normalizeGenericOutputForBaseline(t *config.TaskConfig) {
	if t.Mode == "" {
		t.Mode = config.ModeHTTPURL
	}
	switch t.Mode {
	case config.ModeHTTPURL:
		t.PublicURL = strings.TrimRight(strings.TrimSpace(t.PublicURL), "/")
		t.URLPrefix = ""
		t.PrefixTo = ""
		encode := t.EncodeEnabled()
		t.URLEncode = &encode
	case config.ModeRawPath:
		t.PublicURL = ""
		t.URLPrefix = ""
		t.PrefixTo = ""
		t.URLEncode = nil
	case config.ModePathReplace:
		t.PublicURL = ""
		isLocal := t.SourceType == config.SourceLocalFS
		t.URLPrefix = normalizeGenericPathPrefixForBaseline(t.URLPrefix, isLocal)
		if t.URLPrefix != "" && t.URLPrefix == t.SourceDir {
			t.URLPrefix = ""
		}
		t.PrefixTo = normalizeGenericPathPrefixForBaseline(t.PrefixTo, isLocal)
		encode := t.PathReplaceEncodeEnabled()
		t.URLEncode = &encode
	}
}

func normalizeGenericPathPrefixForBaseline(raw string, isLocalFS bool) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if config.IsHTTPPrefix(s) {
		return strings.TrimRight(s, "/")
	}
	if isLocalFS {
		return filepath.Clean(s)
	}
	if strings.HasPrefix(s, "/") {
		return path.Clean(s)
	}
	return strings.TrimRight(s, "/")
}

func baselineKeyForVersion(alistCfg config.AlistConfig, t config.TaskConfig, version baselineKeyVersion) uint64 {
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
	t.HTTPAuth = nil
	t.SentinelFile = ""
	t.SkipSymlinks = nil
	alistCfg.WaitTime = 0
	alistCfg.Token = ""
	alistCfg.UserAgent = ""

	switch srcType {
	case config.SourceOpenList:
		alistCfg.BaseURL = config.NormalizeBaseURL(alistCfg.BaseURL)
		t.SourceDir = strings.TrimSpace(t.SourceDir)
		if strings.HasPrefix(t.SourceDir, "/") {
			t.SourceDir = path.Clean(t.SourceDir)
		}
		t.TreeFile = ""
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
		t.TreeFile = strings.TrimSpace(t.TreeFile)
		if config.IsOpenListTreeFile(t.TreeFile) {
			alistCfg.BaseURL = config.NormalizeBaseURL(alistCfg.BaseURL)
		} else {
			alistCfg = config.AlistConfig{}
			if config.IsHTTPTreeFile(t.TreeFile) {
				// 忽略 URL 中的认证凭据与临时签名查询串，避免仅刷新凭据导致基线失效。
				t.TreeFile = source.SanitizeURLForLog(t.TreeFile)
			}
		}
		t.SourceDir = strings.TrimSpace(t.SourceDir)
		if strings.HasPrefix(t.SourceDir, "/") {
			t.SourceDir = path.Clean(t.SourceDir)
		}
		t.WithSign = false
		normalizeGenericOutputForBaseline(&t)

	case config.SourceLocalFS:
		alistCfg = config.AlistConfig{}
		t.SourceDir = strings.TrimSpace(t.SourceDir)
		if t.SourceDir != "" {
			t.SourceDir = filepath.Clean(t.SourceDir)
		}
		t.TreeFile = ""
		t.WithSign = false
		normalizeGenericOutputForBaseline(&t)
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

	var payload any
	switch version {
	case baselineKeyV3OpenList:
		// v3.x 序列化结构包含无 omitempty 的 cd2 字段（输出 cd2: {}），保留兼容以平滑迁移 openlist 基线。
		payload = struct {
			Alist config.AlistConfig `yaml:"alist"`
			CD2   struct{}           `yaml:"cd2"`
			Task  config.TaskConfig  `yaml:"task"`
		}{Alist: alistCfg, Task: t}
	case baselineKeyV2OpenList:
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
	default:
		payload = struct {
			Alist config.AlistConfig `yaml:"alist"`
			Task  config.TaskConfig  `yaml:"task"`
		}{alistCfg, t}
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
		t.HTTPAuth = t.HTTPAuth.Clone()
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
	alistCfg    config.AlistConfig
	task        config.TaskConfig
	alistClient *alist.Client
	dlClient    *http.Client
	runner      *strm.Runner
	status      *TaskStatus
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
	taskCopy := *t
	taskCopy.HTTPAuth = t.HTTPAuth.Clone()
	return preparedRun{
		alistCfg:    a.cfg.Alist,
		task:        taskCopy,
		alistClient: a.alistClient,
		dlClient:    a.dlHTTPClient,
		runner:      a.runner,
		status:      st,
	}, nil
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

	src, err := buildSource(prep.alistClient, prep.dlClient, prep.task, log)
	if err != nil {
		return nil, err
	}

	var baseline []string
	var key uint64
	if prep.task.OnlyNew {
		key = baselineKey(prep.alistCfg, prep.task)
		keys := []uint64{key}
		if prep.task.EffectiveSourceType() == config.SourceOpenList {
			keys = append(keys,
				baselineKeyForVersion(prep.alistCfg, prep.task, baselineKeyV3OpenList),
				baselineKeyForVersion(prep.alistCfg, prep.task, baselineKeyV2OpenList),
			)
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
	SourceType   string                 `json:"source_type"`
	Mode         string                 `json:"mode"`
	BaseURL      string                 `json:"base_url"`
	Token        string                 `json:"token"`
	UserAgent    string                 `json:"user_agent"`
	TreeFile     string                 `json:"tree_file"`
	HTTPAuth     *config.HTTPAuthConfig `json:"http_auth,omitempty"`
	PublicURL    string                 `json:"public_url"`
	SourceDir    string                 `json:"source_dir"`
	SentinelFile string                 `json:"sentinel_file"`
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
		if err := config.ValidateHTTPURL(baseURL); err != nil {
			return nil, fmt.Errorf("base_url 非法，%w", err)
		}
		token := strings.TrimSpace(req.Token)
		if token == "" {
			return nil, fmt.Errorf("token 不能为空")
		}
		ua := strings.TrimSpace(req.UserAgent)
		if ua == "" {
			ua = config.DefaultUserAgent
		}
		c := alist.New(baseURL, token, 0, ua)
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

	case config.SourceTree115:
		treeFile := strings.TrimSpace(req.TreeFile)
		if treeFile == "" {
			return nil, fmt.Errorf("tree_file 不能为空")
		}
		dir := strings.TrimSpace(req.SourceDir)
		if !strings.HasPrefix(dir, "/") {
			return nil, fmt.Errorf("source_dir 必须为以 / 开头的树内路径")
		}
		if err := config.ValidateHTTPAuth(req.HTTPAuth); err != nil {
			return nil, err
		}
		mode := strings.TrimSpace(req.Mode)
		pubURL := strings.TrimSpace(req.PublicURL)
		if mode == config.ModeHTTPURL {
			if pubURL == "" {
				return nil, fmt.Errorf("http_url 模式必须配置 public_url")
			}
			if err := config.ValidateHTTPPrefixURL(pubURL); err != nil {
				return nil, fmt.Errorf("public_url %w", err)
			}
		} else if pubURL != "" {
			if err := config.ValidateHTTPPrefixURL(pubURL); err != nil {
				return nil, fmt.Errorf("public_url %w", err)
			}
		}

		var olClient *alist.Client
		if config.IsOpenListTreeFile(treeFile) {
			if _, err := config.ParseOpenListTreePath(treeFile); err != nil {
				return nil, fmt.Errorf("tree_file 非法: %w", err)
			}
			baseURL := config.NormalizeBaseURL(req.BaseURL)
			token := strings.TrimSpace(req.Token)
			if baseURL == "" || token == "" {
				return nil, fmt.Errorf("使用 openlist:// 目录树需要先配置全局 OpenList 连接（base_url 与 token）")
			}
			if err := config.ValidateHTTPURL(baseURL); err != nil {
				return nil, fmt.Errorf("base_url 非法，%w", err)
			}
			ua := strings.TrimSpace(req.UserAgent)
			if ua == "" {
				ua = config.DefaultUserAgent
			}
			olClient = alist.New(baseURL, token, 0, ua)
		}

		probeTask := config.TaskConfig{
			SourceType: config.SourceTree115,
			TreeFile:   treeFile,
			SourceDir:  dir,
			HTTPAuth:   req.HTTPAuth.Clone(),
		}
		probeRes, err := source.ProbeTreeFile(ctx, olClient, source.NewHTTPClient(15*time.Second), probeTask)
		if err != nil {
			return nil, err
		}
		if probeRes.Entries == 0 {
			return nil, fmt.Errorf("目录树中 %s 下没有可扫描条目", path.Clean(dir))
		}
		details := map[string]any{
			"source_kind":  probeRes.SourceKind,
			"matched_file": probeRes.MatchedFile,
			"size":         probeRes.Size,
			"tree_entries": probeRes.Entries,
		}
		if !probeRes.ModTime.IsZero() {
			details["mod_time"] = probeRes.ModTime.Format(time.RFC3339)
		}
		displayName := probeRes.MatchedFile
		if probeRes.SourceKind == "local" {
			displayName = filepath.Base(probeRes.MatchedFile)
		}
		msg := fmt.Sprintf("已匹配目录树 %s，%s 下有 %d 个可扫描条目", displayName, path.Clean(dir), probeRes.Entries)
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
