package api

import (
	"bytes"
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

	"strm-gen/internal/app"
	"strm-gen/internal/config"
)

func boolPtr(v bool) *bool { return &v }

func TestConfigRejectsRemovedOptions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := &config.Config{
		Server: config.ServerConfig{
			Listen: ":8080",
			Auth:   config.AuthConfig{Enabled: boolPtr(false)},
		},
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

func TestRunTaskStatusCodesAndNoTOCTOU(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})

	openList := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"base_path": ""}})
		case "/api/fs/list":
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"content": []any{}}})
		}
	}))
	defer openList.Close()
	defer close(release)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	disabled := false
	cfg := &config.Config{
		Server: config.ServerConfig{Listen: ":8080", Auth: config.AuthConfig{Enabled: boolPtr(false)}},
		Alist:  config.AlistConfig{BaseURL: openList.URL, Token: "tok"},
		Tasks: []config.TaskConfig{
			{ID: "movie", SourceDir: "/movies", TargetDir: filepath.Join(dir, "strm1")},
			{ID: "off", Enabled: &disabled, SourceDir: "/off", TargetDir: filepath.Join(dir, "strm2")},
		},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(cfgPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	handler := New(a).Handler()

	// 不存在 -> 404
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/tasks/missing/run", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing task code = %d, want 404", w.Code)
	}

	// 已禁用 -> 409
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/tasks/off/run", nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("disabled task code = %d, want 409", w.Code)
	}

	// 首次触发返回 202，且立即可从 GET /api/tasks 看到 running: true，第二次立即触发返回 409
	w1 := httptest.NewRecorder()
	handler.ServeHTTP(w1, httptest.NewRequest(http.MethodPost, "/api/tasks/movie/run", nil))
	if w1.Code != http.StatusAccepted {
		t.Fatalf("first run code = %d, want 202 (%s)", w1.Code, w1.Body.String())
	}

	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/api/tasks/movie/run", nil))
	if w2.Code != http.StatusConflict {
		t.Fatalf("second concurrent run code = %d, want 409 (%s)", w2.Code, w2.Body.String())
	}

	wt := httptest.NewRecorder()
	handler.ServeHTTP(wt, httptest.NewRequest(http.MethodGet, "/api/tasks", nil))
	var tasks []TaskView
	if err := json.Unmarshal(wt.Body.Bytes(), &tasks); err != nil {
		t.Fatal(err)
	}
	if !tasks[0].Running {
		t.Fatalf("GET /api/tasks should immediately show running=true after 202")
	}

	<-entered
}

func TestCSRFAndTestAlistValidation(t *testing.T) {
	openList := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"base_path": ""}})
			return
		}
		http.NotFound(w, r)
	}))
	defer openList.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := &config.Config{
		Server: config.ServerConfig{Listen: ":8080", Auth: config.AuthConfig{Enabled: boolPtr(false)}},
		Alist:  config.AlistConfig{BaseURL: openList.URL, Token: "tok"},
		Tasks:  []config.TaskConfig{{ID: "movie", SourceDir: "/movies", TargetDir: filepath.Join(dir, "strm")}},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(cfgPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	handler := New(a).Handler()

	// Sec-Fetch-Site: cross-site 被拒 (403)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/tasks/movie/run"},
		{http.MethodPost, "/api/alist/test"},
		{http.MethodPost, "/api/sources/test"},
		{http.MethodPut, "/api/config"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s %s cross-site code = %d, want 403", tc.method, tc.path, w.Code)
		}
	}

	// 不匹配的 Origin 被拒 (403)
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/movie/run", nil)
	req.Host = "localhost:8080"
	req.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("mismatched Origin code = %d, want 403", w.Code)
	}

	// 非 JSON Content-Type 被拒 (415)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/alist/test"},
		{http.MethodPost, "/api/sources/test"},
		{http.MethodPut, "/api/config"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "text/plain")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("%s %s text/plain code = %d, want 415", tc.method, tc.path, w.Code)
		}
	}

	// /api/alist/test 空参数返回 400
	for _, body := range []string{`{"base_url":"","token":"tok"}`, `{"base_url":"https://a.com","token":" "}`} {
		req := httptest.NewRequest(http.MethodPost, "/api/alist/test", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("testAlist %s code = %d, want 400", body, w.Code)
		}
	}

	// 同源且有效参数通过 (200)
	req = httptest.NewRequest(http.MethodPost, "/api/alist/test",
		strings.NewReader(fmt.Sprintf(`{"base_url":%q,"token":"tok"}`, openList.URL)))
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("valid testAlist code = %d, want 200 (%s)", w.Code, w.Body.String())
	}
}
