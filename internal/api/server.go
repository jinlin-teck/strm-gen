// Package api 提供配置管理、认证鉴权、源连通性测试与任务触发的 HTTP 接口，并内嵌 WebUI。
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
	"sync"
	"time"

	"strm-gen/internal/app"
	"strm-gen/internal/auth"
	"strm-gen/internal/config"
	"strm-gen/internal/source"
	"strm-gen/internal/strm"
)

//go:embed web
var webFS embed.FS

// Server 是 HTTP 服务。
type Server struct {
	app      *app.App
	mux      *http.ServeMux
	handler  http.Handler
	sessions *auth.SessionManager
	limiter  *auth.LoginLimiter
	loginSem chan struct{}
	envAuth  envAuthConfig

	authMu       sync.Mutex
	authRevision uint64
}

// New 创建 HTTP API 服务并初始化会话、限流与安全响应头中间件。
func New(a *app.App) *Server {
	s := &Server{
		app:      a,
		mux:      http.NewServeMux(),
		sessions: auth.NewSessionManager(),
		limiter:  auth.NewLoginLimiter(),
		loginSem: make(chan struct{}, 4),
		envAuth:  loadEnvAuth(),
	}
	s.routes()
	s.handler = withSecurityHeaders(s.mux)
	return s
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

var version string

// SetVersion 设置 WebUI /api/version 返回的版本号，由 main 包注入。
func SetVersion(v string) { version = v }

func (s *Server) routes() {
	// 公开接口（版本、认证状态、初始化、登录、注销与前端静态页面）
	s.mux.HandleFunc("GET /api/version", s.getVersion)
	s.mux.HandleFunc("GET /api/auth/status", s.getAuthStatus)
	s.mux.HandleFunc("POST /api/auth/setup", s.postAuthSetup)
	s.mux.HandleFunc("POST /api/auth/login", s.postAuthLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.postAuthLogout)

	// 受保护业务接口
	s.mux.HandleFunc("GET /api/config", s.requireAuth(s.getConfig))
	s.mux.HandleFunc("PUT /api/config", s.requireAuth(s.putConfig))
	s.mux.HandleFunc("GET /api/tasks", s.requireAuth(s.listTasks))
	s.mux.HandleFunc("POST /api/tasks/{id}/run", s.requireAuth(s.runTask))
	s.mux.HandleFunc("POST /api/alist/test", s.requireAuth(s.testAlist))
	s.mux.HandleFunc("POST /api/sources/test", s.requireAuth(s.testSource))
	s.mux.HandleFunc("POST /api/auth/password", s.requireAuth(s.postAuthPassword))
	s.mux.HandleFunc("PUT /api/auth/settings", s.requireAuth(s.putAuthSettings))

	static, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	s.mux.Handle("GET /", http.FileServerFS(static))
}

func (s *Server) Handler() http.Handler { return s.handler }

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

type sourceTestPayload struct {
	app.SourceTestRequest
	UseSaved bool `json:"use_saved"`
}

func (s *Server) testSource(w http.ResponseWriter, r *http.Request) {
	if err := checkSameOrigin(r); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if err := checkJSONContentType(r); err != nil {
		writeError(w, http.StatusUnsupportedMediaType, err.Error())
		return
	}
	var payload sourceTestPayload
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil {
		writeError(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}

	req := payload.SourceTestRequest
	if payload.UseSaved {
		cfg := s.app.Config()
		normReqBase := config.NormalizeBaseURL(req.BaseURL)
		if req.BaseURL == "" || source.SameOriginURL(normReqBase, cfg.Alist.BaseURL) {
			if req.BaseURL == "" {
				req.BaseURL = cfg.Alist.BaseURL
			}
			if req.Token == "" {
				req.Token = cfg.Alist.Token
			}
			if req.UserAgent == "" {
				req.UserAgent = cfg.Alist.UserAgent
			}
		}
		normReqDAV := config.NormalizeBaseURL(req.WebDAVURL)
		if req.WebDAVURL == "" || source.SameOriginURL(normReqDAV, cfg.CD2.WebDAVURL) {
			if req.WebDAVURL == "" {
				req.WebDAVURL = cfg.CD2.WebDAVURL
			}
			if req.Username == "" {
				req.Username = cfg.CD2.Username
			}
			if req.Password == "" {
				req.Password = cfg.CD2.Password
			}
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	res, err := app.TestSource(ctx, req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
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
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
