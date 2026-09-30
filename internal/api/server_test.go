package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"openlist-strm/internal/app"
	"openlist-strm/internal/config"
)

func TestConfigRejectsRemovedOptions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := &config.Config{
		Alist: config.AlistConfig{BaseURL: "https://alist.example.com", Token: "测试占位"},
		Tasks: []config.TaskConfig{{ID: "movie", SourceDir: "/movies", TargetDir: filepath.Join(dir, "strm")}},
	}
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	handler := New(a).Handler()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		field string
		value any
	}{
		{"watch_interval", 0}, {"watch_mode", ""}, {"mode", "raw_url"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			raw, _ := json.Marshal(cfg)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			body["tasks"].([]any)[0].(map[string]any)[tc.field] = tc.value
			raw, _ = json.Marshal(body)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewReader(raw)))
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.field) {
				t.Fatalf("旧选项应返回 400 并提示字段: %d %s", w.Code, w.Body.String())
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("拒绝配置后不应改写文件: %v", err)
			}
		})
	}
	for _, endpoint := range []string{"/api/config", "/api/tasks"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, endpoint, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s 返回 %d", endpoint, w.Code)
		}
		for _, field := range []string{"watch_interval", "watch_mode", "raw_url"} {
			if strings.Contains(w.Body.String(), field) {
				t.Fatalf("%s 不应返回已删除选项 %s", endpoint, field)
			}
		}
	}
}
