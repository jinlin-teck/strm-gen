// Package api 提供配置管理与任务触发的 HTTP 接口，并内嵌 WebUI。
package api

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"openlist-strm/internal/app"
	"openlist-strm/internal/config"
	"openlist-strm/internal/strm"
)

//go:embed web
var webFS embed.FS

// Server 是 HTTP 服务。
type Server struct {
	app *app.App
	mux *http.ServeMux
}

func New(a *app.App) *Server {
	s := &Server{app: a, mux: http.NewServeMux()}
	s.routes()
	return s
}

var version string

// SetVersion 设置 WebUI /api/version 返回的版本号，由 main 包注入。
func SetVersion(v string) { version = v }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/config", s.getConfig)
	s.mux.HandleFunc("PUT /api/config", s.putConfig)
	s.mux.HandleFunc("GET /api/tasks", s.listTasks)
	s.mux.HandleFunc("POST /api/tasks/{id}/run", s.runTask)
	s.mux.HandleFunc("POST /api/alist/test", s.testAlist)
	s.mux.HandleFunc("GET /api/version", s.getVersion)

	static, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	s.mux.Handle("GET /", http.FileServerFS(static))
}

func (s *Server) Handler() http.Handler { return s.mux }

// --- handlers ---

func (s *Server) getConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.app.Config())
}

func (s *Server) putConfig(w http.ResponseWriter, r *http.Request) {
	if err := checkSameOrigin(r); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if err := checkJSONContentType(r); err != nil {
		writeError(w, http.StatusUnsupportedMediaType, err.Error())
		return
	}
	var cfg config.Config
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	dec.DisallowUnknownFields() // 拒绝未知字段，配置项拼写错误时直接报错而非静默忽略
	if err := dec.Decode(&cfg); err != nil {
		writeError(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if err := s.app.UpdateConfig(&cfg); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// TaskView 是任务配置 + 运行状态 + 下次触发时间的组合视图。
type TaskView struct {
	config.TaskConfig
	Running   bool        `json:"running"`
	LastStart *time.Time  `json:"last_start,omitempty"`
	LastEnd   *time.Time  `json:"last_end,omitempty"`
	LastError string      `json:"last_error,omitempty"`
	Stats     *strm.Stats `json:"stats,omitempty"`
	NextRun   *time.Time  `json:"next_run,omitempty"`
}

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	cfg := s.app.Config()
	statuses := s.app.Statuses()
	nextRuns := s.app.NextRuns()
	views := make([]TaskView, 0, len(cfg.Tasks))
	for _, t := range cfg.Tasks {
		v := TaskView{TaskConfig: t}
		if st, ok := statuses[t.ID]; ok {
			v.Running = st.Running
			v.LastStart = st.LastStart
			v.LastEnd = st.LastEnd
			v.LastError = st.LastError
			if st.Stats != nil {
				v.Stats = st.Stats
			}
		}
		if n, ok := nextRuns[t.ID]; ok {
			v.NextRun = &n
		}
		views = append(views, v)
	}
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) runTask(w http.ResponseWriter, r *http.Request) {
	if err := checkSameOrigin(r); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	id := r.PathValue("id")
	if err := s.app.StartTask(id); err != nil {
		switch {
		case errors.Is(err, app.ErrTaskNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, app.ErrTaskDisabled), errors.Is(err, app.ErrTaskRunning):
			writeError(w, http.StatusConflict, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
}

type testReq struct {
	BaseURL   string `json:"base_url"`
	Token     string `json:"token"`
	UserAgent string `json:"user_agent"`
}

func (s *Server) testAlist(w http.ResponseWriter, r *http.Request) {
	if err := checkSameOrigin(r); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if err := checkJSONContentType(r); err != nil {
		writeError(w, http.StatusUnsupportedMediaType, err.Error())
		return
	}
	var req testReq
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	baseURL := config.NormalizeBaseURL(req.BaseURL)
	if baseURL == "" {
		writeError(w, http.StatusBadRequest, "base_url 不能为空")
		return
	}
	if u, err := url.Parse(baseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		writeError(w, http.StatusBadRequest, "base_url 非法，必须为有效的 http(s) 地址")
		return
	}
	token := strings.TrimSpace(req.Token)
	if token == "" {
		writeError(w, http.StatusBadRequest, "token 不能为空")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := app.TestAlist(ctx, baseURL, token, strings.TrimSpace(req.UserAgent)); err != nil {
		writeError(w, http.StatusBadGateway, "连接失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// --- helpers ---

func checkSameOrigin(r *http.Request) error {
	if sec := r.Header.Get("Sec-Fetch-Site"); sec != "" {
		if sec != "same-origin" && sec != "none" {
			return fmt.Errorf("拒绝跨站请求")
		}
		return nil
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return fmt.Errorf("拒绝跨站请求")
		}
	}
	return nil
}

func checkJSONContentType(r *http.Request) error {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || mediaType != "application/json" {
		return fmt.Errorf("Content-Type 必须为 application/json")
	}
	return nil
}

func (s *Server) getVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": version})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
