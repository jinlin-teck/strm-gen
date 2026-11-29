package strm

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"strm-gen/internal/alist"
	"strm-gen/internal/config"
	"strm-gen/internal/source"
)

func TestRunRemainingModes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var data any
		switch req.URL.Path {
		case "/api/me":
			data = map[string]any{"base_path": "/user"}
		case "/api/fs/list":
			var body struct{ Refresh bool }
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || !body.Refresh {
				t.Errorf("扫描应强制刷新列表: %v", err)
			}
			data = map[string]any{"content": []alist.FsItem{{Name: "movie.mp4", Size: 100, Sign: "test-sign"}}}
		default:
			t.Errorf("不应请求其他端点: %s", req.URL.Path)
			http.NotFound(w, req)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": data})
	}))
	defer server.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hc := &http.Client{Timeout: 10 * time.Second}

	for _, tc := range []struct{ mode, want string }{
		{config.ModeAlistURL, "https://play.example.com/d/user/movies/movie.mp4?sign=test-sign"},
		{config.ModeAlistPath, "/movies/movie.mp4"},
		{config.ModePathReplace, "/mnt/movies/movie.mp4"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			task := config.TaskConfig{Mode: tc.mode, SourceDir: "/movies", TargetDir: t.TempDir(), Concurrency: 2,
				URLPrefix: server.URL + "/d/user", PrefixTo: "/mnt"}
			if tc.mode == config.ModeAlistURL {
				task.PublicURL = "https://play.example.com"
			}
			src := source.NewOpenListSource(alist.New(server.URL, "测试占位", 0, "test-ua"), hc, task, logger)
			runner := New()
			for i := 0; i < 2; i++ {
				stats, entries, err := runner.Run(context.Background(), src, task, nil, logger)
				if err != nil || stats.Failed != 0 || len(entries) != 0 {
					t.Fatalf("普通任务失败或收集了基线: stats=%+v entries=%v err=%v", stats, entries, err)
				}
				if (i == 0 && stats.Created != 1) || (i == 1 && stats.Skipped != 1) {
					t.Fatalf("首次生成、再次跳过的行为错误: %+v", stats)
				}
			}
			content, err := os.ReadFile(filepath.Join(task.TargetDir, "movie.strm"))
			if err != nil || string(content) != tc.want {
				t.Fatalf("生成内容错误: %q，期望 %q，错误 %v", content, tc.want, err)
			}
		})
	}
}

func TestRunSyncDeleteGuards(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hc := &http.Client{Timeout: 10 * time.Second}

	for _, scenario := range []string{"空目录", "部分扫描失败", "正常删除"} {
		t.Run(scenario, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body struct{ Path string }
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body.Path == "/movies/broken" {
					_ = json.NewEncoder(w).Encode(map[string]any{"code": 403, "message": "模拟列目录失败"})
					return
				}
				items := []alist.FsItem{}
				if scenario != "空目录" {
					items = append(items, alist.FsItem{Name: "movie.mp4", Size: 100})
				}
				if scenario == "部分扫描失败" {
					items = append(items, alist.FsItem{Name: "broken", IsDir: true})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"content": items}})
			}))
			defer server.Close()
			task := config.TaskConfig{Mode: config.ModeAlistPath, SourceDir: "/movies", TargetDir: t.TempDir(), Concurrency: 2, SyncDelete: true}
			stale := filepath.Join(task.TargetDir, "stale.strm")
			if err := os.WriteFile(stale, []byte("原有产物"), 0o644); err != nil {
				t.Fatal(err)
			}
			src := source.NewOpenListSource(alist.New(server.URL, "测试占位", 0, "test-ua"), hc, task, logger)
			runner := New()
			stats, _, err := runner.Run(context.Background(), src, task, nil, logger)
			if err != nil {
				t.Fatal(err)
			}
			_, statErr := os.Stat(stale)
			if scenario == "正常删除" {
				if !os.IsNotExist(statErr) || stats.Deleted != 1 {
					t.Fatalf("应删除过期 strm: %+v %v", stats, statErr)
				}
			} else if statErr != nil || stats.Deleted != 0 {
				t.Fatalf("护栏应保留原有产物: %+v %v", stats, statErr)
			}
			if scenario == "部分扫描失败" && stats.Failed != 1 {
				t.Fatalf("应记录列目录失败: %+v", stats)
			}
		})
	}
}

func TestDownloadOneSanitizesErrorAndVerifiesSizeAndPerms(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hc := &http.Client{Timeout: 10 * time.Second}

	t.Run("错误不泄露签名", func(t *testing.T) {
		cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
				}
			}
		}))
		defer cdnSrv.Close()

		alistSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, cdnSrv.URL+"/cdn/file.srt?token=cdn-secret-token", http.StatusFound)
		}))
		defer alistSrv.Close()

		task := config.TaskConfig{SourceDir: "/movies", TargetDir: t.TempDir()}
		src := source.NewOpenListSource(alist.New(alistSrv.URL, "tok", 0, "test-ua"), hc, task, logger)
		runner := New()
		_, err := runner.downloadOne(context.Background(), src, task, source.MediaItem{
			RelPath: "movie.srt", FullID: "/movies/movie.srt", Name: "movie.srt", Size: 10, Sign: "alist-secret-sign",
		}, logger)
		if err == nil {
			t.Fatal("expected download error")
		}
		if strings.Contains(err.Error(), "alist-secret-sign") || strings.Contains(err.Error(), "cdn-secret-token") {
			t.Fatalf("error leaked query signature: %v", err)
		}
	})

	t.Run("成功下载权限0644与大小不符校验", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("12345"))
		}))
		defer srv.Close()

		targetDir := t.TempDir()
		task := config.TaskConfig{SourceDir: "/movies", TargetDir: targetDir}
		src := source.NewOpenListSource(alist.New(srv.URL, "tok", 0, "test-ua"), hc, task, logger)
		runner := New()

		ok, err := runner.downloadOne(context.Background(), src, task, source.MediaItem{
			RelPath: "ok.srt", FullID: "/movies/ok.srt", Name: "ok.srt", Size: 5, Sign: "sig",
		}, logger)
		if err != nil || !ok {
			t.Fatalf("expected successful download, ok=%v err=%v", ok, err)
		}
		fi, err := os.Stat(filepath.Join(targetDir, "ok.srt"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o644 {
			t.Fatalf("file mode = %o, want 0644", fi.Mode().Perm())
		}

		// 大小不符应失败且不保留残留文件
		ok, err = runner.downloadOne(context.Background(), src, task, source.MediaItem{
			RelPath: "bad.srt", FullID: "/movies/bad.srt", Name: "bad.srt", Size: 99, Sign: "sig",
		}, logger)
		if err == nil || ok {
			t.Fatalf("expected size mismatch error, ok=%v err=%v", ok, err)
		}
		if _, err := os.Stat(filepath.Join(targetDir, "bad.srt")); !os.IsNotExist(err) {
			t.Fatalf("failed download left target file: %v", err)
		}
		entries, _ := os.ReadDir(targetDir)
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".tmp") {
				t.Fatalf("leftover temp file: %s", e.Name())
			}
		}
	})
}

func TestRunConcurrencyZeroSameStemAndBadNames(t *testing.T) {
	listCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var data any
		switch req.URL.Path {
		case "/api/me":
			data = map[string]any{"base_path": ""}
		case "/api/fs/list":
			listCalls++
			if listCalls > 5 {
				t.Error("unexpected extra list call (possible DFS loop)")
				http.Error(w, "loop", http.StatusInternalServerError)
				return
			}
			data = map[string]any{
				"content": []alist.FsItem{
					{Name: "..", IsDir: true},
					{Name: ".", IsDir: true},
					{Name: "", IsDir: true},
					{Name: "bad/dir", IsDir: true},
					{Name: "movie.mp4", Size: 100},
					{Name: "movie.mkv", Size: 200},
				},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": data})
	}))
	defer server.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hc := &http.Client{Timeout: 10 * time.Second}
	targetDir := t.TempDir()
	task := config.TaskConfig{
		Mode:        config.ModeAlistPath,
		SourceDir:   "/movies",
		TargetDir:   targetDir,
		Concurrency: 0,
		Overwrite:   true,
	}
	src := source.NewOpenListSource(alist.New(server.URL, "tok", 0, "test-ua"), hc, task, logger)
	runner := New()

	stats, _, err := runner.Run(context.Background(), src, task, nil, logger)
	if err != nil || stats.Failed != 0 || stats.Created != 2 || stats.Scanned != 2 {
		t.Fatalf("unexpected run result: stats=%+v err=%v", stats, err)
	}

	task.Concurrency = 8
	stats, _, err = runner.Run(context.Background(), src, task, nil, logger)
	if err != nil || stats.Failed != 0 || stats.Created != 2 {
		t.Fatalf("concurrent same-stem failed: stats=%+v err=%v", stats, err)
	}
	entries, _ := os.ReadDir(targetDir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}
}

func TestRunTree115MinVideosGuardAndNegativeSizeSkip(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	treePath := filepath.Join(dir, "tree.txt")
	tree := []byte("|——media\n| |——a.mkv\n| |——a.srt\n| |——空目录\n")
	if err := os.WriteFile(treePath, tree, 0o644); err != nil {
		t.Fatal(err)
	}
	writeTreeChecksum(t, treePath, tree)
	mountDir := filepath.Join(dir, "mount")
	_ = os.MkdirAll(mountDir, 0o755)
	_ = os.WriteFile(filepath.Join(mountDir, "a.srt"), []byte("sub"), 0o644)

	targetDir := filepath.Join(dir, "out")
	_ = os.MkdirAll(targetDir, 0o755)
	stale := filepath.Join(targetDir, "stale.strm")
	_ = os.WriteFile(stale, []byte("old"), 0o644)
	existingSub := filepath.Join(targetDir, "a.srt")
	_ = os.WriteFile(existingSub, []byte("keep-local"), 0o644)

	// min_videos_for_delete=2 且实际只有 1 个视频时，应跳过 sync_delete；Size=-1 的已有非空伴生文件应跳过覆盖
	task := config.TaskConfig{
		SourceType:         config.SourceTree115,
		TreeFile:           treePath,
		SourceDir:          "/media",
		TargetDir:          targetDir,
		Mode:               config.ModeMountPath,
		MountRoot:          mountDir,
		SyncDelete:         true,
		MinVideosForDelete: 2,
		Download:           config.DownloadConfig{Enable: true, Subtitle: true, Concurrency: 1},
	}
	src := source.NewTree115Source(config.CD2Config{}, nil, &http.Client{}, task, logger)
	stats, _, err := New().Run(context.Background(), src, task, nil, logger)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Created != 1 || stats.Downloaded != 0 || stats.Deleted != 0 {
		t.Fatalf("期望生成 1 个 strm、跳过已有非空伴生、且因阈值保护不删除，实际: %+v", stats)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("min_videos_for_delete 护栏应保留 stale.strm: %v", err)
	}
	if b, _ := os.ReadFile(existingSub); string(b) != "keep-local" {
		t.Fatalf("已有非空伴生文件不应被覆盖，实际 %q", b)
	}
}

func writeTreeChecksum(t *testing.T, treePath string, tree []byte) {
	t.Helper()
	checksum := fmt.Sprintf("%x  -\n", sha256.Sum256(tree))
	if err := os.WriteFile(treePath+".sha256", []byte(checksum), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunTree115SyncDeleteRequiresCompleteExport(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	treePath := filepath.Join(t.TempDir(), "tree.txt")
	target := t.TempDir()
	task := config.TaskConfig{
		SourceType: config.SourceTree115, TreeFile: treePath, SourceDir: "/media",
		TargetDir: target, Mode: config.ModeMountPath, MountRoot: t.TempDir(), SyncDelete: true,
	}
	writeTree := func(tree []byte) {
		t.Helper()
		if err := os.WriteFile(treePath, tree, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func() (*Stats, error) {
		src := source.NewTree115Source(config.CD2Config{}, nil, nil, task, logger)
		stats, _, err := New().Run(context.Background(), src, task, nil, logger)
		return stats, err
	}
	full := []byte("|——media\n| |——keep.mkv\n| |——later.mkv\n")
	short := []byte("|——media\n| |——keep.mkv\n")
	writeTree(full)
	if stats, err := run(); err != nil || stats.Created != 2 {
		t.Fatalf("没有校验文件时仍应生成 STRM: %+v, %v", stats, err)
	}
	writeTree(short)
	if stats, err := run(); err != nil || stats.Deleted != 0 {
		t.Fatalf("没有校验文件时应跳过同步删除: %+v, %v", stats, err)
	}
	writeTreeChecksum(t, treePath, full)
	if stats, err := run(); err != nil || stats.Deleted != 0 {
		t.Fatalf("校验文件不匹配时应跳过同步删除: %+v, %v", stats, err)
	}
	malformed := []byte("|——media\n| |——keep.mkv\n| |——")
	writeTree(malformed)
	writeTreeChecksum(t, treePath, malformed)
	if _, err := run(); err == nil {
		t.Fatal("目录树末尾存在不完整的条目，应报告扫描失败")
	}
	if _, err := os.Stat(filepath.Join(target, "later.strm")); err != nil {
		t.Fatalf("扫描失败后应保留已有 STRM: %v", err)
	}
	writeTree(short)
	writeTreeChecksum(t, treePath, short)
	if stats, err := run(); err != nil || stats.Deleted != 1 {
		t.Fatalf("校验匹配的有效目录树应执行同步删除: %+v, %v", stats, err)
	}

	olderTree := filepath.Join(filepath.Dir(treePath), "older.txt")
	if err := os.WriteFile(olderTree, short, 0o644); err != nil {
		t.Fatal(err)
	}
	writeTreeChecksum(t, olderTree, short)
	olderTime := time.Now().Add(-time.Hour)
	if err := os.Chtimes(olderTree, olderTime, olderTime); err != nil {
		t.Fatal(err)
	}
	writeTree(full)
	writeTreeChecksum(t, treePath, full)
	if stats, err := run(); err != nil || stats.Created != 1 {
		t.Fatalf("重建完整目录树产物失败: %+v, %v", stats, err)
	}
	writeTree(nil)
	task.TreeFile = filepath.Join(filepath.Dir(treePath), "*.txt")
	if stats, err := run(); err != nil || stats.Deleted != 0 {
		t.Fatalf("最新导出为空，glob 回退到旧文件时应跳过同步删除: %+v, %v", stats, err)
	}
}

func TestRunLocalFSAliasPreservesOriginalSTRM(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	root := t.TempDir()
	original := filepath.Join(root, "original")
	if err := os.Mkdir(original, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(original, "movie.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	skipSymlinks := false
	task := config.TaskConfig{
		SourceType: config.SourceLocalFS, SourceDir: root, TargetDir: t.TempDir(),
		Mode: config.ModeLocalPath, SkipSymlinks: &skipSymlinks, SyncDelete: true,
	}
	run := func() (*Stats, error) {
		src := source.NewLocalFSSource(task, logger)
		stats, _, err := New().Run(context.Background(), src, task, nil, logger)
		return stats, err
	}
	if stats, err := run(); err != nil || stats.Created != 1 {
		t.Fatalf("首次生成失败: %+v, %v", stats, err)
	}
	if err := os.Symlink("original", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if stats, err := run(); err != nil || stats.Created != 1 || stats.Deleted != 0 {
		t.Fatalf("应生成软链接路径的 STRM，并保留原路径的 STRM: %+v, %v", stats, err)
	}
	if _, err := os.Stat(filepath.Join(task.TargetDir, "original", "movie.strm")); err != nil {
		t.Fatal(err)
	}
}

func TestRunLocalFSWalkFailureBlocksSyncDelete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 用户会忽略目录 0000 权限")
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srcDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(srcDir, "keep.mkv"), []byte("v"), 0o644)
	lockedDir := filepath.Join(srcDir, "locked")
	_ = os.MkdirAll(filepath.Join(lockedDir, "nested"), 0o755)
	_ = os.WriteFile(filepath.Join(lockedDir, "nested", "hidden.mkv"), []byte("v"), 0o644)
	_ = os.Chmod(lockedDir, 0o000)
	defer func() { _ = os.Chmod(lockedDir, 0o755) }()

	targetDir := t.TempDir()
	stale := filepath.Join(targetDir, "locked", "nested", "hidden.strm")
	_ = os.MkdirAll(filepath.Dir(stale), 0o755)
	_ = os.WriteFile(stale, []byte("/mnt/hidden.mkv"), 0o644)

	noSkip := false
	task := config.TaskConfig{
		SourceType:   config.SourceLocalFS,
		SourceDir:    srcDir,
		TargetDir:    targetDir,
		Mode:         config.ModeLocalPath,
		SyncDelete:   true,
		SkipSymlinks: &noSkip,
	}
	src := source.NewLocalFSSource(task, logger)
	stats, _, err := New().Run(context.Background(), src, task, nil, logger)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Failed == 0 || stats.Deleted != 0 {
		t.Fatalf("子目录读取失败应计入 Failed 且跳过 sync_delete，实际: %+v", stats)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("应保留受影响子树的已有 .strm: %v", err)
	}
}
