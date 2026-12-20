package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"strm-gen/internal/alist"
	"strm-gen/internal/config"
)

// 测试服务器仅提供内存目录，不访问真实 OpenList。
type testOpenList struct {
	mu       sync.Mutex
	dirs     map[string][]alist.FsItem
	fail     string
	requests int
	entered  chan struct{}
	release  chan struct{}
}

func (s *testOpenList) set(dir string, items ...alist.FsItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirs[dir] = items
}

func (s *testOpenList) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/me" {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"base_path": ""}})
		return
	}
	if r.URL.Path != "/api/fs/list" {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Path    string `json:"path"`
		Refresh bool   `json:"refresh"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !body.Refresh {
		http.Error(w, "测试要求刷新目录", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.requests++
	items := append([]alist.FsItem(nil), s.dirs[body.Path]...)
	fail, entered, release := s.fail == body.Path, s.entered, s.release
	s.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
	}
	if fail {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 403, "message": "测试目录暂不可用"})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"content": items, "total": len(items)}})
}

func testVideo(name string, size int64) alist.FsItem {
	return alist.FsItem{Name: name, Size: size}
}

func newTestApp(t *testing.T, onlyNew bool, cron string) (*App, *testOpenList, string) {
	t.Helper()
	remote := &testOpenList{dirs: map[string][]alist.FsItem{}}
	server := httptest.NewServer(remote)
	t.Cleanup(server.Close)
	dir := t.TempDir()
	cfg := &config.Config{
		Server: config.ServerConfig{Listen: ":8080"},
		Alist:  config.AlistConfig{BaseURL: server.URL, Token: "synthetic-test-token"},
		Tasks:  []config.TaskConfig{{ID: "media", SourceDir: "/media", TargetDir: filepath.Join(dir, "output"), Mode: config.ModeAlistPath, OnlyNew: onlyNew, Cron: cron}},
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	a := openTestApp(t, cfgPath)
	return a, remote, cfgPath
}

func openTestApp(t *testing.T, cfgPath string) *App {
	t.Helper()
	a, err := New(cfgPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a
}

func updateTestConfig(t *testing.T, a *App, mutate func(*config.Config)) {
	t.Helper()
	cfg := a.Config()
	cfg.Tasks = append([]config.TaskConfig(nil), cfg.Tasks...)
	mutate(&cfg)
	if err := a.UpdateConfig(&cfg); err != nil {
		t.Fatal(err)
	}
}

func requireSTRM(t *testing.T, a *App, name string, exists bool) {
	t.Helper()
	p := filepath.Join(a.Config().Tasks[0].TargetDir, name+".strm")
	content, err := os.ReadFile(p)
	if !exists {
		if !os.IsNotExist(err) {
			t.Fatalf("%s 不应生成，错误 = %v", p, err)
		}
		return
	}
	if err != nil || !strings.Contains(string(content), name+".mkv") {
		t.Fatalf("%s 内容 = %q，错误 = %v", p, content, err)
	}
}

func runTestTask(t *testing.T, a *App, created int) {
	t.Helper()
	stats, err := a.RunTask(context.Background(), "media")
	if err != nil {
		t.Fatal(err)
	}
	if stats.Created != created || stats.Failed != 0 {
		t.Fatalf("期望生成 %d 个文件且无失败，实际 %+v", created, stats)
	}
}

func TestOnlyNewBaselineLifecycle(t *testing.T) {
	a, remote, cfgPath := newTestApp(t, true, "")
	remote.set("/media", testVideo("old.mkv", 10))
	runTestTask(t, a, 0)
	requireSTRM(t, a, "old", false)

	a.Close()
	a = openTestApp(t, cfgPath)
	remote.set("/media", testVideo("old.mkv", 10), testVideo("new.mkv", 20))
	runTestTask(t, a, 1)
	requireSTRM(t, a, "old", false)
	requireSTRM(t, a, "new", true)

	remote.set("/media", testVideo("old.mkv", 11), testVideo("new.mkv", 20))
	runTestTask(t, a, 1)
	requireSTRM(t, a, "old", true)
}

func TestOnlyNewMigratesV2OpenListBaseline(t *testing.T) {
	a, remote, _ := newTestApp(t, true, "")
	updateTestConfig(t, a, func(cfg *config.Config) {
		cfg.Tasks[0].VideoExts = []string{".mkv"}
	})
	cfg := a.Config()
	legacyAlist, legacyTask := cfg.Alist, cfg.Tasks[0]
	legacyAlist.BaseURL = "https://example.invalid"
	legacyTask.TargetDir = "/tmp/output"
	const v2FixtureKey uint64 = 9177134808595114652
	if got := baselineKeyForVersion(legacyAlist, legacyTask, baselineKeyV2OpenList); got != v2FixtureKey {
		t.Fatalf("v2 基线指纹 = %d，期望 %d", got, v2FixtureKey)
	}

	legacyKey := baselineKeyForVersion(cfg.Alist, cfg.Tasks[0], baselineKeyV2OpenList)
	if err := a.baselines.Save("media", legacyKey, []string{"/media/old.mkv:10"}); err != nil {
		t.Fatal(err)
	}
	remote.set("/media", testVideo("old.mkv", 10), testVideo("new.mkv", 20))
	runTestTask(t, a, 1)
	requireSTRM(t, a, "old", false)
	requireSTRM(t, a, "new", true)
	currentKey := baselineKey(cfg.Alist, cfg.Tasks[0])
	if entries, ok := a.baselines.Load("media", currentKey); !ok || len(entries) != 2 {
		t.Fatalf("应在生成增量后保存新版基线，实际 %v", entries)
	}
}

func TestOnlyNewMigratesV3OpenListBaseline(t *testing.T) {
	a, remote, _ := newTestApp(t, true, "")
	updateTestConfig(t, a, func(cfg *config.Config) {
		cfg.Tasks[0].VideoExts = []string{".mkv"}
	})
	cfg := a.Config()
	v3Key := baselineKeyForVersion(cfg.Alist, cfg.Tasks[0], baselineKeyV3OpenList)
	currentKey := baselineKey(cfg.Alist, cfg.Tasks[0])
	if v3Key == currentKey {
		t.Fatalf("v3 与 v4 指纹应不同以验证迁移回退路径: %d", v3Key)
	}

	if err := a.baselines.Save("media", v3Key, []string{"/media/old.mkv:10"}); err != nil {
		t.Fatal(err)
	}
	remote.set("/media", testVideo("old.mkv", 10), testVideo("new.mkv", 20))
	runTestTask(t, a, 1)
	requireSTRM(t, a, "old", false)
	requireSTRM(t, a, "new", true)
	if entries, ok := a.baselines.Load("media", currentKey); !ok || len(entries) != 2 {
		t.Fatalf("v3 基线迁移后应保存 v4 基线，实际 %v", entries)
	}
}

func TestOnlyNewFailureKeepsBaselineForRetry(t *testing.T) {
	a, remote, cfgPath := newTestApp(t, true, "")
	remote.set("/media", testVideo("old.mkv", 10))
	runTestTask(t, a, 0)
	baselinePath := filepath.Join(filepath.Dir(cfgPath), "baselines", "media.json")
	before, err := os.ReadFile(baselinePath)
	if err != nil {
		t.Fatal(err)
	}

	remote.set("/media", testVideo("old.mkv", 10), alist.FsItem{Name: "sub", IsDir: true})
	remote.set("/media/sub", testVideo("new.mkv", 20))
	remote.mu.Lock()
	remote.fail = "/media/sub"
	remote.mu.Unlock()
	stats, err := a.RunTask(context.Background(), "media")
	if err != nil || stats.Failed != 1 {
		t.Fatalf("期望记录扫描失败，stats = %+v，错误 = %v", stats, err)
	}
	after, err := os.ReadFile(baselinePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("失败运行更新了基线，错误 = %v", err)
	}

	remote.mu.Lock()
	remote.fail = ""
	remote.mu.Unlock()
	runTestTask(t, a, 1)
	requireSTRM(t, a, filepath.Join("sub", "new"), true)
	requireSTRM(t, a, "old", false)
}

func TestOnlyNewEmptyBaselineSurvivesRestart(t *testing.T) {
	a, remote, cfgPath := newTestApp(t, true, "")
	runTestTask(t, a, 0)
	a.Close()
	a = openTestApp(t, cfgPath)
	remote.set("/media", testVideo("first.mkv", 10))
	runTestTask(t, a, 1)
	requireSTRM(t, a, "first", true)
}

func TestOnlyNewConfigChanges(t *testing.T) {
	t.Run("运行设置保留基线", func(t *testing.T) {
		a, remote, _ := newTestApp(t, true, "")
		remote.set("/media", testVideo("old.mkv", 10))
		runTestTask(t, a, 0)
		updateTestConfig(t, a, func(c *config.Config) {
			c.Tasks[0].Name = "改名"
			c.Tasks[0].Cron = "0 0 0 1 1 *"
			c.Tasks[0].Concurrency = 3
			c.Tasks[0].Download.Concurrency = 4
			c.Alist.WaitTime = 1
			disabled := false
			c.Tasks[0].Enabled = &disabled
		})
		if _, err := a.RunTask(context.Background(), "media"); err == nil || !strings.Contains(err.Error(), "禁用") {
			t.Fatalf("禁用任务应拒绝运行：%v", err)
		}
		updateTestConfig(t, a, func(c *config.Config) { c.Tasks[0].Enabled = nil })
		remote.set("/media", testVideo("old.mkv", 10), testVideo("new.mkv", 20))
		runTestTask(t, a, 1)
		requireSTRM(t, a, "old", false)
	})
	for name, mutate := range map[string]func(*config.Config){
		"源目录":  func(c *config.Config) { c.Tasks[0].SourceDir = "/other" },
		"目标目录": func(c *config.Config) { c.Tasks[0].TargetDir = filepath.Join(c.Tasks[0].TargetDir, "other") },
		"内容模式": func(c *config.Config) { c.Tasks[0].Mode = config.ModeAlistURL },
		"扫描后缀": func(c *config.Config) { c.Tasks[0].VideoExts = []string{".mkv"} },
	} {
		t.Run(name, func(t *testing.T) {
			a, remote, _ := newTestApp(t, true, "")
			remote.set("/media", testVideo("old.mkv", 10))
			runTestTask(t, a, 0)
			updateTestConfig(t, a, mutate)
			source := a.Config().Tasks[0].SourceDir
			remote.set(source, testVideo("old.mkv", 10), testVideo("new.mkv", 20))
			runTestTask(t, a, 0)
			requireSTRM(t, a, "new", false)
			remote.set(source, testVideo("old.mkv", 10), testVideo("new.mkv", 20), testVideo("later.mkv", 30))
			runTestTask(t, a, 1)
			requireSTRM(t, a, "later", true)
		})
	}
}

func TestOnlyNewExecutionOptionsKeepBaseline(t *testing.T) {
	for name, mutate := range map[string]func(*config.Config){
		"sync_delete": func(c *config.Config) { c.Tasks[0].SyncDelete = true },
		"token":       func(c *config.Config) { c.Alist.Token = "another-synthetic-test-token" },
		"user_agent":  func(c *config.Config) { c.Alist.UserAgent = "TestBrowser/1.0" },
	} {
		t.Run(name, func(t *testing.T) {
			a, remote, _ := newTestApp(t, true, "")
			remote.set("/media", testVideo("old.mkv", 10))
			runTestTask(t, a, 0)
			updateTestConfig(t, a, mutate)
			remote.set("/media", testVideo("old.mkv", 10), testVideo("new.mkv", 20))
			runTestTask(t, a, 1)
			requireSTRM(t, a, "old", false)
			requireSTRM(t, a, "new", true)
		})
	}
}

func TestOnlyNewOverwriteToggleKeepsBaseline(t *testing.T) {
	a, remote, _ := newTestApp(t, true, "")
	remote.set("/media", testVideo("old.mkv", 10))
	runTestTask(t, a, 0)
	remote.set("/media", testVideo("old.mkv", 10), testVideo("existing.mkv", 20))
	runTestTask(t, a, 1)
	local := filepath.Join(a.Config().Tasks[0].TargetDir, "existing.strm")
	if err := os.WriteFile(local, []byte("needs-refresh"), 0o644); err != nil {
		t.Fatal(err)
	}
	updateTestConfig(t, a, func(c *config.Config) { c.Tasks[0].Overwrite = true })
	remote.set("/media", testVideo("old.mkv", 10), testVideo("existing.mkv", 20), testVideo("new.mkv", 30))
	runTestTask(t, a, 2)
	requireSTRM(t, a, "old", false)
	requireSTRM(t, a, "existing", true)
	requireSTRM(t, a, "new", true)

	updateTestConfig(t, a, func(c *config.Config) { c.Tasks[0].Overwrite = false })
	if err := os.WriteFile(local, []byte("keep-local-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	remote.set("/media", testVideo("old.mkv", 10), testVideo("existing.mkv", 20), testVideo("new.mkv", 30), testVideo("latest.mkv", 40))
	runTestTask(t, a, 1)
	requireSTRM(t, a, "old", false)
	requireSTRM(t, a, "latest", true)
	content, err := os.ReadFile(local)
	if err != nil || string(content) != "keep-local-content" {
		t.Fatalf("关闭 overwrite 后不应覆盖已有 STRM，内容 = %q，错误 = %v", content, err)
	}
}

func TestRunTaskMutualExclusionAndCancellation(t *testing.T) {
	for name, onlyNew := range map[string]bool{"普通执行": false, "建立基线": true} {
		t.Run(name, func(t *testing.T) {
			a, remote, cfgPath := newTestApp(t, onlyNew, "")
			remote.set("/media", testVideo("old.mkv", 10))
			remote.mu.Lock()
			remote.entered, remote.release = make(chan struct{}, 1), make(chan struct{})
			entered, release := remote.entered, remote.release
			remote.mu.Unlock()
			t.Cleanup(func() { close(release) })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := a.RunTask(ctx, "media"); done <- err }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("任务未开始扫描")
			}
			if _, err := a.RunTask(context.Background(), "media"); err == nil || !strings.Contains(err.Error(), "正在运行") {
				t.Fatalf("并发任务应被拒绝：%v", err)
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("取消错误 = %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("取消后任务未退出")
			}
			status := a.Statuses()["media"]
			if status.Running || status.LastEnd == nil || status.LastError == "" {
				t.Fatalf("取消后状态未收尾：%+v", status)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(cfgPath), "baselines", "media.json")); !os.IsNotExist(err) {
				t.Fatalf("取消任务不应建立基线：%v", err)
			}

			remote.mu.Lock()
			remote.entered, remote.release = nil, nil
			remote.mu.Unlock()
			wantCreated := 1
			if onlyNew {
				wantCreated = 0
			}
			runTestTask(t, a, wantCreated)
			if _, err := a.RunTask(ctx, "media"); !errors.Is(err, context.Canceled) {
				t.Fatalf("已取消上下文应拒绝运行：%v", err)
			}
		})
	}
}

func TestCronAndConfigLoadingDoNotScanImmediately(t *testing.T) {
	a, remote, _ := newTestApp(t, false, "0 0 0 1 1 *")
	remote.set("/media", testVideo("scheduled.mkv", 10))
	updateTestConfig(t, a, func(c *config.Config) { c.Tasks[0].Name = "改名" })
	time.Sleep(30 * time.Millisecond)
	remote.mu.Lock()
	requests := remote.requests
	remote.mu.Unlock()
	if requests != 0 {
		t.Fatalf("启动或热加载立即扫描了 %d 次", requests)
	}
	if len(a.NextRuns()) != 1 {
		t.Fatal("未注册 cron")
	}

	updateTestConfig(t, a, func(c *config.Config) { c.Tasks[0].Cron = "@every 1s" })
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := a.Statuses()["media"]
		if st.LastEnd != nil && !st.Running {
			requireSTRM(t, a, "scheduled", true)
			if st.Stats == nil || st.Stats.Created != 1 {
				t.Fatalf("cron 未通过任务执行入口记录结果：%+v", st)
			}
			updateTestConfig(t, a, func(c *config.Config) { disabled := false; c.Tasks[0].Enabled = &disabled })
			if len(a.NextRuns()) != 0 {
				t.Fatal("禁用任务仍注册 cron")
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("cron 未按计划触发任务")
}

func TestBaselineKeyNormalization(t *testing.T) {
	alistCfg := config.AlistConfig{BaseURL: "https://alist.example.com", Token: "tok"}

	t1 := config.TaskConfig{
		ID:        "t1",
		Mode:      config.ModePathReplace,
		SourceDir: "/movies",
		TargetDir: "/media/movies",
		URLPrefix: "https://alist.example.com/d/nas",
		PrefixTo:  "/mnt/nas",
	}
	k1 := baselineKey(alistCfg, t1)
	tr := true
	t2 := t1
	t2.URLEncode = &tr
	if k2 := baselineKey(alistCfg, t2); k1 != k2 {
		t.Fatalf("URLEncode nil 与 &true 应计算出相同的指纹: %d != %d", k1, k2)
	}

	t3 := t1
	t3.PublicURL = "https://public.example.com"
	if k3 := baselineKey(alistCfg, t3); k3 != k1 {
		t.Fatalf("path_replace 模式下 public_url 不应影响指纹: %d != %d", k3, k1)
	}

	t4 := config.TaskConfig{
		ID:        "t4",
		Mode:      config.ModeAlistURL,
		SourceDir: "/movies",
		TargetDir: "/media/movies",
	}
	k4 := baselineKey(alistCfg, t4)
	t5 := t4
	t5.URLPrefix = "https://alist.example.com/d/nas"
	if k5 := baselineKey(alistCfg, t5); k5 != k4 {
		t.Fatalf("alist_url 模式下 url_prefix 不应影响指纹: %d != %d", k5, k4)
	}

	t6 := t4
	t6.VideoExts = []string{".MP4", " mkv "}
	t7 := t4
	t7.VideoExts = []string{".mkv", ".mp4"}
	if baselineKey(alistCfg, t6) != baselineKey(alistCfg, t7) {
		t.Fatal("等价的视频后缀写法应计算出相同指纹")
	}

	// tree_115: 修改 HTTPAuth 或 HTTP URL 中的查询签名/凭据不应影响指纹，修改 public_url 应改变指纹
	treeTask := config.TaskConfig{
		ID:         "tree",
		SourceType: config.SourceTree115,
		TreeFile:   "http://u1:p1@192.168.1.10:8090/tree.txt?sign=old",
		HTTPAuth:   &config.HTTPAuthConfig{Username: "u1", Password: "p1"},
		SourceDir:  "/media/电影",
		TargetDir:  "/strm/115",
		Mode:       config.ModeHTTPURL,
		PublicURL:  "http://192.168.1.10:19798/dav/115/media/电影",
	}
	tk1 := baselineKey(alistCfg, treeTask)
	treeTaskAuthChanged := treeTask
	treeTaskAuthChanged.TreeFile = "http://u2:p2@192.168.1.10:8090/tree.txt?sign=new"
	treeTaskAuthChanged.HTTPAuth = &config.HTTPAuthConfig{Header: "Bearer fresh"}
	if tk2 := baselineKey(alistCfg, treeTaskAuthChanged); tk1 != tk2 {
		t.Fatalf("修改 HTTPAuth 或 URL 凭据不应使 tree_115 基线失效: %d != %d", tk1, tk2)
	}
	treeTask2 := treeTask
	treeTask2.PublicURL = "http://192.168.1.10:19798/dav/115/other"
	if tk3 := baselineKey(alistCfg, treeTask2); tk1 == tk3 {
		t.Fatal("修改 public_url 应使 tree_115 基线失效")
	}

	// openlist:// 目录树：更换 alist.base_url 应改变指纹，但仅更换 token 不改变指纹
	olTree := config.TaskConfig{
		ID:         "tree-ol",
		SourceType: config.SourceTree115,
		TreeFile:   "openlist:///115/目录树/*_目录树.txt",
		SourceDir:  "/media",
		TargetDir:  "/strm/115-ol",
		Mode:       config.ModeRawPath,
	}
	ol1 := baselineKey(alistCfg, olTree)
	alistNewToken := alistCfg
	alistNewToken.Token = "new-tok"
	if ol2 := baselineKey(alistNewToken, olTree); ol1 != ol2 {
		t.Fatal("仅更换 alist.token 不应使 openlist:// 目录树基线失效")
	}
	alistOtherHost := config.AlistConfig{BaseURL: "https://other-alist.example.com", Token: "tok"}
	if ol3 := baselineKey(alistOtherHost, olTree); ol1 == ol3 {
		t.Fatal("更换 alist.base_url 应使 openlist:// 目录树基线失效")
	}

	// local_fs: 修改 sentinel_file / skip_symlinks 不应影响指纹
	localTask := config.TaskConfig{
		ID:           "nas",
		SourceType:   config.SourceLocalFS,
		SourceDir:    "/mnt/nas/movies",
		TargetDir:    "/strm/nas",
		Mode:         config.ModeHTTPURL,
		PublicURL:    "http://192.168.1.20:8090/movies",
		SentinelFile: "/mnt/nas/movies/.mounted",
	}
	lk1 := baselineKey(alistCfg, localTask)
	noSkip := false
	localTask2 := localTask
	localTask2.SentinelFile = "/mnt/nas/movies/.other"
	localTask2.SkipSymlinks = &noSkip
	if lk2 := baselineKey(alistCfg, localTask2); lk1 != lk2 {
		t.Fatalf("修改 sentinel_file/skip_symlinks 不应使 local_fs 基线失效: %d != %d", lk1, lk2)
	}

	// path_replace：末尾斜杠与等价 url_prefix（留空 vs 等于 source_dir）不应使基线失效
	pr1 := config.TaskConfig{
		ID:         "pr",
		SourceType: config.SourceTree115,
		TreeFile:   "/mnt/115/tree.txt",
		SourceDir:  "/media/电影",
		TargetDir:  "/strm/115",
		Mode:       config.ModePathReplace,
		PrefixTo:   "/mnt/115/media/电影",
	}
	pr2 := pr1
	pr2.URLPrefix = "/media/电影/"
	pr2.PrefixTo = "/mnt/115/media/电影/"
	if baselineKey(alistCfg, pr1) != baselineKey(alistCfg, pr2) {
		t.Fatal("path_replace 等价 url_prefix/prefix_to 末尾斜杠不应使基线失效")
	}
}

func TestMultiSourceEndToEndTree115AndLocalFS(t *testing.T) {
	root := t.TempDir()
	treeFile := filepath.Join(root, "tree.txt")
	if err := os.WriteFile(treeFile, []byte("|——media\n| |——old.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nasDir := filepath.Join(root, "nas")
	_ = os.MkdirAll(nasDir, 0o755)
	_ = os.WriteFile(filepath.Join(nasDir, ".strm-mounted"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(nasDir, "movie.mp4"), []byte("video"), 0o644)
	_ = os.WriteFile(filepath.Join(nasDir, "movie.srt"), []byte("sub"), 0o644)

	cfgPath := filepath.Join(root, "config.yaml")
	cfg := &config.Config{
		Server: config.ServerConfig{Listen: ":8080"},
		Tasks: []config.TaskConfig{
			{
				ID:         "tree",
				SourceType: config.SourceTree115,
				TreeFile:   treeFile,
				SourceDir:  "/media",
				TargetDir:  filepath.Join(root, "out-tree"),
				Mode:       config.ModePathReplace,
				PrefixTo:   "/mnt/115/media",
				OnlyNew:    true,
			},
			{
				ID:           "nas",
				SourceType:   config.SourceLocalFS,
				SourceDir:    nasDir,
				TargetDir:    filepath.Join(root, "out-nas"),
				Mode:         config.ModeHTTPURL,
				PublicURL:    "http://192.168.1.20:8090/movies",
				SentinelFile: filepath.Join(nasDir, ".strm-mounted"),
				Download:     config.DownloadConfig{Enable: true, Subtitle: true, Concurrency: 1},
			},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	a := openTestApp(t, cfgPath)

	// tree_115 首次建立基线不生成，新增后生成
	st1, err := a.RunTask(context.Background(), "tree")
	if err != nil || st1.Scanned != 1 || st1.Created != 0 {
		t.Fatalf("tree 首次建立基线异常: %+v err=%v", st1, err)
	}
	_ = os.WriteFile(treeFile, []byte("|——media\n| |——old.mkv\n| |——new.mkv\n"), 0o644)
	st2, err := a.RunTask(context.Background(), "tree")
	if err != nil || st2.Created != 1 || st2.BaselineSkipped != 1 {
		t.Fatalf("tree 增量运行异常: %+v err=%v", st2, err)
	}

	// local_fs 正常生成 + 伴生拷贝
	stNas, err := a.RunTask(context.Background(), "nas")
	if err != nil || stNas.Created != 1 || stNas.Downloaded != 1 {
		t.Fatalf("nas 运行异常: %+v err=%v", stNas, err)
	}
}

func TestBaselineStoreNullEntriesDefensive(t *testing.T) {
	dir := t.TempDir()
	store := newBaselineStore(dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p := filepath.Join(dir, "media.json")
	if err := os.WriteFile(p, []byte(`{"key": 12345, "entries": null}`), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, ok := store.Load("media", 12345)
	if !ok || entries == nil || len(entries) != 0 {
		t.Fatalf("Load 应防御性返回空非 nil 切片: ok=%v, entries=%v", ok, entries)
	}
	if err := store.Save("nil_task", 54321, nil); err != nil {
		t.Fatalf("Save nil failed: %v", err)
	}
	loaded, ok := store.Load("nil_task", 54321)
	if !ok || loaded == nil {
		t.Fatalf("Save nil 后 Load 应返回非 nil 切片: ok=%v, loaded=%v", ok, loaded)
	}
}

func TestSnapshotStatsScannedVideoCountOnly(t *testing.T) {
	a, remote, _ := newTestApp(t, true, "")
	updateTestConfig(t, a, func(c *config.Config) {
		c.Tasks[0].Download.Enable = true
		c.Tasks[0].Download.Subtitle = true
	})
	remote.set("/media",
		testVideo("movie1.mp4", 100),
		testVideo("movie2.mkv", 200),
		alist.FsItem{Name: "movie1.srt", Size: 10},
		alist.FsItem{Name: "movie2.ass", Size: 20},
	)
	stats, err := a.RunTask(context.Background(), "media")
	if err != nil {
		t.Fatal(err)
	}
	if stats.Scanned != 2 {
		t.Fatalf("首次建立基线时 Scanned 应仅为视频文件数 2，实际为 %d", stats.Scanned)
	}
}

func TestBaselineSaveErrorPropagatesAndBlocksSuccess(t *testing.T) {
	a, remote, cfgPath := newTestApp(t, true, "")
	remote.set("/media", testVideo("old.mkv", 10))
	baselinesBlocker := filepath.Join(filepath.Dir(cfgPath), "baselines")
	if err := os.WriteFile(baselinesBlocker, []byte("not-a-dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunTask(context.Background(), "media"); err == nil {
		t.Fatal("基线保存失败时 RunTask 必须报错")
	}
	st := a.Statuses()["media"]
	if st.LastError == "" {
		t.Fatalf("期望写入 LastError，实际状态: %+v", st)
	}
}

func TestInFlightOnlyNewDoesNotResurrectPrunedBaseline(t *testing.T) {
	for _, scenario := range []string{"关闭only_new", "删除任务"} {
		t.Run(scenario, func(t *testing.T) {
			a, remote, cfgPath := newTestApp(t, true, "")
			remote.set("/media", testVideo("old.mkv", 10))
			runTestTask(t, a, 0)

			baselinePath := filepath.Join(filepath.Dir(cfgPath), "baselines", "media.json")
			if _, err := os.Stat(baselinePath); err != nil {
				t.Fatalf("基线应已存在: %v", err)
			}

			remote.set("/media", testVideo("old.mkv", 10), testVideo("new.mkv", 20))
			remote.mu.Lock()
			entered, release := make(chan struct{}, 1), make(chan struct{})
			remote.entered, remote.release = entered, release
			remote.mu.Unlock()

			done := make(chan error, 1)
			go func() {
				_, err := a.RunTask(context.Background(), "media")
				done <- err
			}()

			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				close(release)
				t.Fatal("任务未进入扫描")
			}

			updateTestConfig(t, a, func(c *config.Config) {
				if scenario == "关闭only_new" {
					c.Tasks[0].OnlyNew = false
				} else {
					c.Tasks = nil
				}
			})
			if _, err := os.Stat(baselinePath); !os.IsNotExist(err) {
				close(release)
				t.Fatalf("热加载后旧基线应已被清理: %v", err)
			}

			close(release)
			if err := <-done; err != nil {
				t.Fatalf("在途任务执行失败: %v", err)
			}
			if _, err := os.Stat(baselinePath); !os.IsNotExist(err) {
				t.Fatalf("在途任务不应复活已作废的基线文件: %v", err)
			}
		})
	}
}

func TestStartTaskSyncReservationAndCloseWaits(t *testing.T) {
	a, remote, _ := newTestApp(t, false, "")
	remote.set("/media", testVideo("movie.mkv", 10))
	remote.mu.Lock()
	entered, release := make(chan struct{}, 1), make(chan struct{})
	remote.entered, remote.release = entered, release
	remote.mu.Unlock()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	if err := a.StartTask("media"); err != nil {
		t.Fatalf("StartTask 失败: %v", err)
	}
	if !a.Statuses()["media"].Running {
		t.Fatal("StartTask 返回后 Running 应立即为 true")
	}
	if err := a.StartTask("media"); !errors.Is(err, ErrTaskRunning) {
		t.Fatalf("并发 StartTask 应返回 ErrTaskRunning，实际: %v", err)
	}

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("任务未开始扫描")
	}

	closed := make(chan struct{})
	go func() {
		a.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("Close 未能在取消在途任务后及时返回")
	}
	if st := a.Statuses()["media"]; st.Running {
		t.Fatalf("Close 返回后任务仍显示运行中: %+v", st)
	}
}

func TestBaselineKeyPathAndURLNormalization(t *testing.T) {
	a1 := config.AlistConfig{BaseURL: "https://alist.example.com/", Token: "tok1"}
	a2 := config.AlistConfig{BaseURL: "alist.example.com", Token: "tok2"}
	t1 := config.TaskConfig{ID: "t", SourceDir: "/movies/", TargetDir: "/media/out/", Mode: config.ModeAlistURL, PublicURL: "https://pub.example.com/"}
	t2 := config.TaskConfig{ID: "t", SourceDir: "/movies", TargetDir: "/media/out", Mode: config.ModeAlistURL, PublicURL: "https://pub.example.com"}

	if k1, k2 := baselineKey(a1, t1), baselineKey(a2, t2); k1 != k2 {
		t.Fatalf("等价 BaseURL/SourceDir/TargetDir/PublicURL 应产生相同指纹: %d != %d", k1, k2)
	}
}
