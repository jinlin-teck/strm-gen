package strm

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestRunBaselineFilteringAndSyncDelete(t *testing.T) {
	hc := &http.Client{Timeout: 10 * time.Second}
	for _, tc := range []struct {
		name                           string
		onlyNew, video, subtitle, fail bool
		wantDeleted, wantSkipped       int
	}{
		{"全部视频属于基线仍删除过期产物", true, true, false, false, 1, 1},
		{"显式视频基线不依赖任务开关", false, true, false, false, 1, 1},
		{"显式字幕基线不依赖任务开关", false, true, true, false, 1, 2},
		{"仅基线字幕不能放行删除", true, false, true, false, 0, 1},
		{"空目录仍保护产物", true, false, false, false, 0, 0},
		{"基线视频加扫描失败仍保护产物", true, true, false, true, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var data any
				switch req.URL.Path {
				case "/api/me":
					data = map[string]any{"base_path": ""}
				case "/api/fs/list":
					var body struct{ Path string }
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body.Path == "/movies/broken" {
						_ = json.NewEncoder(w).Encode(map[string]any{"code": 403, "message": "模拟目录失败"})
						return
					}
					items := []alist.FsItem{}
					if tc.video {
						items = append(items, alist.FsItem{Name: "old.mp4", Size: 100})
					}
					if tc.subtitle {
						items = append(items, alist.FsItem{Name: "old.srt", Size: 8})
					}
					if tc.fail {
						items = append(items, alist.FsItem{Name: "broken", IsDir: true})
					}
					data = map[string]any{"content": items}
				default:
					http.NotFound(w, req)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": data})
			}))
			defer server.Close()
			task := config.TaskConfig{Mode: config.ModeAlistPath, SourceDir: "/movies", TargetDir: t.TempDir(),
				Concurrency: 2, OnlyNew: tc.onlyNew, SyncDelete: true,
				Download: config.DownloadConfig{Enable: tc.subtitle, Subtitle: tc.subtitle, Concurrency: 1}}
			stale := filepath.Join(task.TargetDir, "stale.strm")
			if err := os.WriteFile(stale, []byte("原有产物"), 0o644); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			src := source.NewOpenListSource(alist.New(server.URL, "测试占位", 0, "test-ua"), hc, task, logger)
			stats, entries, err := New().Run(context.Background(), src, task,
				[]string{"/movies/old.mp4:100", "/movies/old.srt:8"}, logger)
			if err != nil || stats.Created != 0 || stats.Downloaded != 0 || stats.BaselineSkipped != tc.wantSkipped || stats.Deleted != tc.wantDeleted {
				t.Fatalf("基线过滤或同步删除错误: stats=%+v err=%v logs=%s", stats, err, logs.String())
			}
			if stats.Scanned != 0 || (tc.fail && stats.Failed != 1) || (!tc.fail && stats.Failed != 0) {
				t.Fatalf("处理范围和失败计数错误: %+v", stats)
			}
			_, err = os.Stat(stale)
			if (tc.wantDeleted == 1 && !os.IsNotExist(err)) || (tc.wantDeleted == 0 && err != nil) {
				t.Fatalf("过期产物的保留状态错误: %v", err)
			}
			if tc.wantDeleted == 1 && strings.Contains(logs.String(), "同步删除失败") {
				t.Fatalf("基线过滤不应触发空扫描告警: %s", logs.String())
			}
			if !tc.onlyNew && len(entries) != 0 {
				t.Fatalf("普通任务不应收集基线: %v", entries)
			}
		})
	}
}
