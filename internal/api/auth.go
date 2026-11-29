package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"strm-gen/internal/auth"
	"strm-gen/internal/config"
)

const (
	sessionCookieName  = "strm_gen_session"
	ephemeralSessionHR = 12
)

var (
	errAlreadySetup   = errors.New("已完成初始化设置，请使用登录或安全设置接口")
	errSkipNotAllowed = errors.New("当前配置不允许跳过认证初始化")
)

type envAuthConfig struct {
	disabled    bool
	username    string
	hasPassword bool
	rawPassword string
	apiKey      string
	setupToken  string
}

func loadEnvAuth() envAuthConfig {
	disabled := parseBoolEnv(os.Getenv("STRM_GEN_AUTH_DISABLED"))
	username := strings.TrimSpace(os.Getenv("STRM_GEN_AUTH_USERNAME"))
	rawPass := os.Getenv("STRM_GEN_AUTH_PASSWORD")
	apiKey := strings.TrimSpace(os.Getenv("STRM_GEN_API_KEY"))
	return envAuthConfig{
		disabled:    disabled,
		username:    username,
		hasPassword: rawPass != "",
		rawPassword: rawPass,
		apiKey:      apiKey,
		setupToken:  strings.TrimSpace(os.Getenv("STRM_GEN_SETUP_TOKEN")),
	}
}

func parseBoolEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

type effectiveAuth struct {
	revision       uint64
	enabled        bool
	setupRequired  bool
	allowSkipSetup bool
	envAuthManaged bool
	envUsername    bool
	envAPIKey      bool
	envManaged     bool
	username       string
	passwordHash   string
	envPassword    string
	hasPassword    bool
	sessionHours   int
	apiKey         string
}

func (s *Server) authState() effectiveAuth {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	return s.authStateLocked()
}

func (s *Server) authStateLocked() effectiveAuth {
	cfg := s.app.Config().Server.Auth
	username := cfg.EffectiveUsername()
	envUsername := s.envAuth.username != ""
	if envUsername {
		username = s.envAuth.username
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	envAPIKey := s.envAuth.apiKey != ""
	if envAPIKey {
		apiKey = s.envAuth.apiKey
	}
	envAuthManaged := s.envAuth.disabled || s.envAuth.hasPassword
	st := effectiveAuth{
		revision:       s.authRevision,
		enabled:        !s.envAuth.disabled,
		envAuthManaged: envAuthManaged,
		envUsername:    envUsername,
		envAPIKey:      envAPIKey,
		envManaged:     envAuthManaged || envUsername || envAPIKey,
		username:       username,
		passwordHash:   cfg.PasswordHash,
		hasPassword:    cfg.PasswordHash != "",
		sessionHours:   cfg.EffectiveSessionHours(),
		apiKey:         apiKey,
	}
	switch {
	case s.envAuth.disabled:
		// 显式关闭认证的环境变量优先。
	case s.envAuth.hasPassword:
		st.envPassword = s.envAuth.rawPassword
		st.passwordHash = ""
		st.hasPassword = true
	case cfg.Enabled != nil && !*cfg.Enabled:
		st.enabled = false
	case !st.hasPassword:
		st.setupRequired = true
		st.allowSkipSetup = cfg.Enabled == nil
	}
	return st
}

func (s *Server) requestAuthState(r *http.Request) (effectiveAuth, bool) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	st := s.authStateLocked()
	return st, s.isRequestAuthenticated(r, st)
}

func (s *Server) revokeSessionsLocked() {
	s.authRevision++
	s.sessions.RevokeAll()
}

func (st effectiveAuth) verifyPassword(plain string) bool {
	if st.envAuthManaged && st.envPassword != "" {
		return subtle.ConstantTimeCompare([]byte(plain), []byte(st.envPassword)) == 1
	}
	return auth.VerifyPassword(plain, st.passwordHash)
}

func (s *Server) isRequestAuthenticated(r *http.Request, st effectiveAuth) bool {
	if !st.enabled {
		return true
	}
	if st.apiKey != "" {
		authz := strings.TrimSpace(r.Header.Get("Authorization"))
		if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
			token := strings.TrimSpace(authz[7:])
			if subtle.ConstantTimeCompare([]byte(token), []byte(st.apiKey)) == 1 {
				return true
			}
		}
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	_, ok := s.sessions.Validate(c.Value)
	return ok
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st, authed := s.requestAuthState(r)
		if !authed {
			if st.setupRequired {
				writeJSON(w, http.StatusUnauthorized, map[string]string{
					"error": "请先完成管理员初始化设置",
					"code":  "setup_required",
				})
				return
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "请先登录",
				"code":  "unauthorized",
			})
			return
		}
		next(w, r)
	}
}

func isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string, maxAgeSeconds int) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   maxAgeSeconds,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureRequest(r),
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureRequest(r),
	})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}

// --- handlers ---

func (s *Server) getAuthStatus(w http.ResponseWriter, r *http.Request) {
	st, authed := s.requestAuthState(r)
	// 未登录且不处于首次引导期时，仅返回登录页必要字段，避免匿名枚举管理员用户名或 API Key 存在性。
	if !authed && !st.setupRequired {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":          st.enabled,
			"setup_required":   false,
			"allow_skip_setup": false,
			"authenticated":    false,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":                st.enabled,
		"setup_required":         st.setupRequired,
		"allow_skip_setup":       st.allowSkipSetup,
		"setup_token_configured": st.setupRequired && s.envAuth.setupToken != "",
		"authenticated":          authed,
		"username":               st.username,
		"env_managed":            st.envManaged,
		"env_auth_managed":       st.envAuthManaged,
		"env_username":           st.envUsername,
		"env_api_key":            st.envAPIKey,
		"has_password":           st.hasPassword,
		"session_hours":          st.sessionHours,
		"has_api_key":            st.apiKey != "",
	})
}

type setupAuthReq struct {
	Disable    bool   `json:"disable"`
	Username   string `json:"username"`
	Password   string `json:"password"`
	SetupToken string `json:"setup_token"`
}

func (s *Server) postAuthSetup(w http.ResponseWriter, r *http.Request) {
	if err := checkSameOrigin(r); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if err := checkJSONContentType(r); err != nil {
		writeError(w, http.StatusUnsupportedMediaType, err.Error())
		return
	}
	st := s.authState()
	if !st.setupRequired {
		writeError(w, http.StatusForbidden, errAlreadySetup.Error())
		return
	}
	var req setupAuthReq
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if s.envAuth.setupToken == "" {
		writeError(w, http.StatusForbidden, "请先通过环境变量 STRM_GEN_SETUP_TOKEN 配置初始化令牌")
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(req.SetupToken)), []byte(s.envAuth.setupToken)) != 1 {
		writeError(w, http.StatusForbidden, "初始化令牌不正确")
		return
	}

	if req.Disable {
		if !st.allowSkipSetup {
			writeError(w, http.StatusForbidden, errSkipNotAllowed.Error())
			return
		}
		s.authMu.Lock()
		defer s.authMu.Unlock()
		if err := s.app.UpdateAuthConfig(func(a *config.AuthConfig) error {
			if a.PasswordHash != "" || a.Enabled != nil {
				return errSkipNotAllowed
			}
			f := false
			a.Enabled = &f
			return nil
		}); err != nil {
			if errors.Is(err, errSkipNotAllowed) || errors.Is(err, errAlreadySetup) {
				writeError(w, http.StatusForbidden, err.Error())
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.revokeSessionsLocked()
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "enabled": false})
		return
	}

	username := strings.TrimSpace(req.Username)
	if username == "" {
		username = st.username
	} else if st.envUsername && username != st.username {
		writeError(w, http.StatusBadRequest, "管理员用户名当前由环境变量托管")
		return
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if err := s.app.UpdateAuthConfig(func(a *config.AuthConfig) error {
		// 持写锁二次确认仍未初始化，防止并发初始化 TOCTOU 覆盖管理员凭据。
		if a.PasswordHash != "" || (a.Enabled != nil && !*a.Enabled) {
			return errAlreadySetup
		}
		t := true
		a.Enabled = &t
		a.Username = username
		a.PasswordHash = hash
		return nil
	}); err != nil {
		if errors.Is(err, errAlreadySetup) {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.revokeSessionsLocked()
	hours := s.authStateLocked().sessionHours
	token, err := s.sessions.Create(username, time.Duration(hours)*time.Hour)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.setSessionCookie(w, r, token, hours*3600)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"enabled":  true,
		"username": username,
	})
}

type loginReq struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Remember bool   `json:"remember"`
}

func (s *Server) postAuthLogin(w http.ResponseWriter, r *http.Request) {
	if err := checkSameOrigin(r); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if err := checkJSONContentType(r); err != nil {
		writeError(w, http.StatusUnsupportedMediaType, err.Error())
		return
	}
	st := s.authState()
	if st.setupRequired {
		writeError(w, http.StatusConflict, "请先完成管理员初始化设置")
		return
	}
	if !st.enabled {
		writeError(w, http.StatusBadRequest, "当前未启用登录认证")
		return
	}

	var req loginReq
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}

	ip := clientIP(r)
	if ok, wait := s.limiter.TryBegin(ip); !ok {
		sec := int(wait.Seconds())
		if sec < 1 {
			sec = 1
		}
		w.Header().Set("Retry-After", fmt.Sprintf("%d", sec))
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("登录失败次数过多，请 %d 秒后重试", sec))
		return
	}
	result := auth.LoginCanceled
	defer func() {
		s.limiter.End(ip, result)
	}()

	// 有界并发槽限制同时进行的 PBKDF2 计算，防止低功耗设备 CPU 耗尽。
	select {
	case s.loginSem <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-s.loginSem }()
	if r.Context().Err() != nil {
		return
	}

	userOK := subtle.ConstantTimeCompare([]byte(strings.TrimSpace(req.Username)), []byte(st.username)) == 1
	passOK := st.verifyPassword(req.Password)
	if !userOK || !passOK {
		result = auth.LoginFailed
		writeError(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}

	s.authMu.Lock()
	defer s.authMu.Unlock()
	if st.revision != s.authRevision {
		writeError(w, http.StatusConflict, "认证配置已变更，请重新登录")
		return
	}
	result = auth.LoginSucceeded
	hours := s.authStateLocked().sessionHours
	ttlHours := hours
	maxAge := 0
	if req.Remember {
		maxAge = hours * 3600
	} else if ttlHours > ephemeralSessionHR {
		ttlHours = ephemeralSessionHR
	}
	token, err := s.sessions.Create(st.username, time.Duration(ttlHours)*time.Hour)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.setSessionCookie(w, r, token, maxAge)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"username": st.username,
	})
}

func (s *Server) postAuthLogout(w http.ResponseWriter, r *http.Request) {
	if err := checkSameOrigin(r); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		s.sessions.Delete(c.Value)
	}
	s.clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type updatePasswordReq struct {
	CurrentPassword string `json:"current_password"`
	Username        string `json:"username"`
	NewPassword     string `json:"new_password"`
}

func (s *Server) postAuthPassword(w http.ResponseWriter, r *http.Request) {
	if err := checkSameOrigin(r); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if err := checkJSONContentType(r); err != nil {
		writeError(w, http.StatusUnsupportedMediaType, err.Error())
		return
	}
	st, authed := s.requestAuthState(r)
	if !authed {
		writeError(w, http.StatusUnauthorized, "请先登录")
		return
	}
	if st.envAuthManaged {
		writeError(w, http.StatusBadRequest, "当前认证凭据由环境变量托管，无法通过 WebUI 修改")
		return
	}
	var req updatePasswordReq
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}

	if st.hasPassword && !auth.VerifyPassword(req.CurrentPassword, st.passwordHash) {
		writeError(w, http.StatusForbidden, "当前密码不正确")
		return
	}

	newUser := strings.TrimSpace(req.Username)
	if newUser == "" {
		newUser = st.username
	} else if st.envUsername && newUser != st.username {
		writeError(w, http.StatusBadRequest, "管理员用户名当前由环境变量托管")
		return
	}

	newHash := st.passwordHash
	if req.NewPassword != "" {
		var err error
		newHash, err = auth.HashPassword(req.NewPassword)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	} else if newHash == "" {
		writeError(w, http.StatusBadRequest, "新密码不能为空")
		return
	}

	s.authMu.Lock()
	defer s.authMu.Unlock()
	if st.revision != s.authRevision || !s.isRequestAuthenticated(r, s.authStateLocked()) {
		writeError(w, http.StatusConflict, "认证配置已变更，请重新登录")
		return
	}
	if err := s.app.UpdateAuthConfig(func(a *config.AuthConfig) error {
		a.Username = newUser
		a.PasswordHash = newHash
		if a.Enabled == nil {
			t := true
			a.Enabled = &t
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.revokeSessionsLocked()
	updated := s.authStateLocked()
	if updated.enabled {
		token, err := s.sessions.Create(newUser, time.Duration(updated.sessionHours)*time.Hour)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.setSessionCookie(w, r, token, updated.sessionHours*3600)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"username": newUser,
		"enabled":  updated.enabled,
	})
}

type authSettingsReq struct {
	Enabled      *bool   `json:"enabled"`
	SessionHours *int    `json:"session_hours"`
	APIKey       *string `json:"api_key"`
}

func (s *Server) putAuthSettings(w http.ResponseWriter, r *http.Request) {
	if err := checkSameOrigin(r); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if err := checkJSONContentType(r); err != nil {
		writeError(w, http.StatusUnsupportedMediaType, err.Error())
		return
	}
	var req authSettingsReq
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	st := s.authStateLocked()
	if !s.isRequestAuthenticated(r, st) {
		writeError(w, http.StatusUnauthorized, "请先登录")
		return
	}

	if req.Enabled != nil {
		if st.envAuthManaged {
			writeError(w, http.StatusBadRequest, "认证开关当前由环境变量托管")
			return
		}
		if *req.Enabled && !st.hasPassword {
			writeError(w, http.StatusBadRequest, "请先设置管理员密码后再启用登录认证")
			return
		}
	}
	if req.APIKey != nil && st.envAPIKey {
		writeError(w, http.StatusBadRequest, "API Key 当前由环境变量托管")
		return
	}
	if req.SessionHours != nil && (*req.SessionHours < 1 || *req.SessionHours > 8760) {
		writeError(w, http.StatusBadRequest, "会话有效期必须在 1~8760 小时之间")
		return
	}

	if err := s.app.UpdateAuthConfig(func(a *config.AuthConfig) error {
		if req.Enabled != nil {
			v := *req.Enabled
			a.Enabled = &v
		}
		if req.SessionHours != nil {
			a.SessionHours = *req.SessionHours
		}
		if req.APIKey != nil {
			a.APIKey = strings.TrimSpace(*req.APIKey)
		}
		return nil
	}); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.Enabled != nil && *req.Enabled != st.enabled {
		s.revokeSessionsLocked()
		s.clearSessionCookie(w, r)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
