package strm

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"openlist-strm/internal/alist"
	"openlist-strm/internal/config"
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
			runner := New(alist.New(server.URL, "测试占位", 0, "test-ua"))
			for i := 0; i < 2; i++ {
				stats, entries, err := runner.Run(context.Background(), task, nil, logger)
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
			runner := New(alist.New(server.URL, "测试占位", 0, "test-ua"))
			stats, _, err := runner.Run(context.Background(), task, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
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

	t.Run("错误不泄露签名", func(t *testing.T) {
		var cdnSrv *httptest.Server
		cdnSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

		runner := New(alist.New(alistSrv.URL, "tok", 0, "test-ua"))
		task := config.TaskConfig{SourceDir: "/movies", TargetDir: t.TempDir()}
		_, err := runner.downloadOne(context.Background(), task, "", alist.FsItem{Name: "movie.srt", Size: 10, Sign: "alist-secret-sign"}, "/movies/movie.srt", logger)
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

		runner := New(alist.New(srv.URL, "tok", 0, "test-ua"))
		targetDir := t.TempDir()
		task := config.TaskConfig{SourceDir: "/movies", TargetDir: targetDir}

		ok, err := runner.downloadOne(context.Background(), task, "", alist.FsItem{Name: "ok.srt", Size: 5, Sign: "sig"}, "/movies/ok.srt", logger)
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
		ok, err = runner.downloadOne(context.Background(), task, "", alist.FsItem{Name: "bad.srt", Size: 99, Sign: "sig"}, "/movies/bad.srt", logger)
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
	runner := New(alist.New(server.URL, "tok", 0, "test-ua"))

	// Concurrency: 0 不应死锁；同名异后缀并发写入不应失败也不应残留 .tmp
	targetDir := t.TempDir()
	task := config.TaskConfig{
		Mode:        config.ModeAlistPath,
		SourceDir:   "/movies",
		TargetDir:   targetDir,
		Concurrency: 0,
		Overwrite:   true,
	}
	stats, _, err := runner.Run(context.Background(), task, nil, logger)
	if err != nil || stats.Failed != 0 || stats.Created != 2 || stats.Scanned != 2 {
		t.Fatalf("unexpected run result: stats=%+v err=%v", stats, err)
	}

	task.Concurrency = 8
	stats, _, err = runner.Run(context.Background(), task, nil, logger)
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
