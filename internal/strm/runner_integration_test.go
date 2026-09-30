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
