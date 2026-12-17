package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"strm-gen/internal/auth"
	"strm-gen/internal/config"
)

const (
	sessionCookieName  = "strm_gen_session"
	ephemeralSessionHR = 12
	// minSetupTokenLen 限制首次引导令牌的最小长度，避免短令牌被暴力猜测。
	minSetupTokenLen = 16
)

var (
	errAlreadySetup   = errors.New("已完成初始化设置，请使用登录或安全设置接口")
	errSkipNotAllowed = errors.New("当前配置不允许跳过认证初始化")
	errAuthDisabled   = errors.New("登录认证已关闭，无法修改管理员凭据或 API Key")
)

type envAuthConfig struct {
	disabled           bool
	username           string
	hasPassword        bool
	rawPassword        string
	apiKey             string
	setupToken         string
	setupTokenTooShort bool
	trustedProxies     []netip.Prefix
}

func loadEnvAuth() envAuthConfig {
	disabled := parseBoolEnv(os.Getenv("STRM_GEN_AUTH_DISABLED"))
	username := strings.TrimSpace(os.Getenv("STRM_GEN_AUTH_USERNAME"))
	rawPass := os.Getenv("STRM_GEN_AUTH_PASSWORD")
	apiKey := strings.TrimSpace(os.Getenv("STRM_GEN_API_KEY"))
	setupToken := strings.TrimSpace(os.Getenv("STRM_GEN_SETUP_TOKEN"))
	return envAuthConfig{
		disabled:           disabled,
		username:           username,
		hasPassword:        rawPass != "",
		rawPassword:        rawPass,
		apiKey:             apiKey,
		setupToken:         setupToken,
		setupTokenTooShort: setupToken != "" && len(setupToken) < minSetupTokenLen,
		trustedProxies:     parseTrustedProxies(os.Getenv("STRM_GEN_TRUSTED_PROXIES")),
	}
}

// parseTrustedProxies 解析逗号分隔的可信反向代理地址或 CIDR（如 127.0.0.1,10.0.0.0/8）。
// 未配置时不信任任何转发头，避免伪造 X-Forwarded-For 绕过登录限流。
func parseTrustedProxies(raw string) []netip.Prefix {
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "/") {
			if p, err := netip.ParsePrefix(part); err == nil {
				// isTrustedProxy 会比较 Unmap() 后的地址，CIDR 也需规范化为等价 IPv4 前缀，
				// 否则 ::ffff:192.168.1.0/120 这类 IPv4-mapped 前缀永远匹配不上。
				if addr := p.Addr(); addr.Is4In6() && p.Bits() >= 96 {
					p = netip.PrefixFrom(addr.Unmap(), p.Bits()-96)
				}
				out = append(out, p.Masked())
			}
			continue
		}
		if addr, err := netip.ParseAddr(part); err == nil {
			addr = addr.Unmap()
			out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
		}
	}
	return out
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
	disabledMode   bool // 认证被显式关闭（config.enabled=false），而非无密码初始化阶段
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
		st.disabledMode = true
	case s.envAuth.hasPassword:
		st.envPassword = s.envAuth.rawPassword
		st.passwordHash = ""
		st.hasPassword = true
	case cfg.Enabled != nil && !*cfg.Enabled:
		st.enabled = false
		st.disabledMode = true
	case !st.hasPassword:
		st.setupRequired = true
		st.allowSkipSetup = cfg.Enabled == nil
	}
	return st
}

// canManageCredentials 判断当前请求是否可修改管理员凭据或 API Key。
// 免认证模式下所有请求都会被 isRequestAuthenticated 视为已认证，因此显式关闭认证时
// 必须提供初始化令牌（X-Setup-Token 请求头，且环境变量已配置足够长的 STRM_GEN_SETUP_TOKEN）
// 才能修改凭据/API Key/认证策略，防止匿名植入凭据或锁定管理员。
func (s *Server) canManageCredentials(r *http.Request, st effectiveAuth) bool {
	if !st.disabledMode {
		return true
	}
	if s.envAuth.setupToken == "" || s.envAuth.setupTokenTooShort {
		return false
	}
	return verifySetupToken(r, s.envAuth.setupToken)
}

// verifySetupToken 从请求头 X-Setup-Token 读取初始化令牌（避免混入 JSON 请求体影响现有客户端）。
func verifySetupToken(r *http.Request, expected string) bool {
	got := strings.TrimSpace(r.Header.Get("X-Setup-Token"))
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

// rejectCredentialChange 在免认证模式下拒绝无有效 X-Setup-Token 的凭据变更请求，
// 并通过登录限流器对失败的令牌尝试计数，防止暴力猜测初始化令牌。
func (s *Server) rejectCredentialChange(w http.ResponseWriter, r *http.Request) {
	ip, result, ok := s.throttleAuthRequest(w, r, "初始化令牌校验失败次数过多")
	if !ok {
		return
	}
	*result = auth.LoginFailed
	s.finishThrottle(ip, result)
	writeError(w, http.StatusForbidden, errAuthDisabled.Error())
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

func (s *Server) isTrustedProxy(addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, p := range s.envAuth.trustedProxies {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// clientIP 返回用于登录限流的客户端 IP。仅当直连对端属于 STRM_GEN_TRUSTED_PROXIES
// 时才解析 X-Forwarded-For / X-Real-IP，避免客户端伪造转发头绕过限流。
func (s *Server) clientIP(r *http.Request) string {
	remote := strings.TrimSpace(r.RemoteAddr)
	host, _, err := net.SplitHostPort(remote)
	if err == nil && host != "" {
		remote = host
	}
	addr, err := netip.ParseAddr(strings.Trim(remote, "[]"))
	if err != nil || !s.isTrustedProxy(addr) {
		if remote == "" {
			return "unknown"
		}
		return remote
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			v := strings.TrimSpace(parts[i])
			if h, _, err := net.SplitHostPort(v); err == nil {
				v = h
			}
			a, err := netip.ParseAddr(strings.Trim(v, "[]"))
			if err != nil {
				continue
			}
			if !s.isTrustedProxy(a) {
				return a.Unmap().String()
			}
		}
	}
	if xrip := strings.TrimSpace(r.Header.Get("X-Real-IP")); xrip != "" {
		if a, err := netip.ParseAddr(strings.Trim(xrip, "[]")); err == nil && !s.isTrustedProxy(a) {
			return a.Unmap().String()
		}
	}
	return remote
}

// --- handlers ---

func (s *Server) getAuthStatus(w http.ResponseWriter, r *http.Request) {
	st, authed := s.requestAuthState(r)
	// 未登录且不处于首次引导期时，仅返回登录页必要字段，避免匿名枚举管理员用户名或 API Key 存在性。
	if !authed && !st.setupRequired {
		// 该分支仅在已启用认证且未登录时到达，因此不返回 disabled_mode 等内部模式标志。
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
		"disabled_mode":          st.disabledMode,
		"setup_required":         st.setupRequired,
		"allow_skip_setup":       st.allowSkipSetup,
		"setup_token_required":   st.disabledMode && s.envAuth.setupToken != "" && !s.envAuth.setupTokenTooShort,
		"setup_token_configured": st.setupRequired && s.envAuth.setupToken != "" && !s.envAuth.setupTokenTooShort,
		"setup_token_too_short":  st.setupRequired && s.envAuth.setupTokenTooShort,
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

// authThrottle 以与登录相同的滑动窗口限流与并发槽保护易被暴力猜测的认证接口。
// 返回的 release 必须在处理结束时调用；allowed 为 false 时表示已拒绝并写入响应。
func (s *Server) throttleAuthRequest(w http.ResponseWriter, r *http.Request, failMsg string) (ip string, result *auth.LoginResult, ok bool) {
	ip = s.clientIP(r)
	if allowed, wait := s.limiter.TryBegin(ip); !allowed {
		sec := max(int(wait.Seconds()), 1)
		w.Header().Set("Retry-After", fmt.Sprintf("%d", sec))
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("%s，请 %d 秒后重试", failMsg, sec))
		return ip, nil, false
	}
	res := auth.LoginCanceled
	select {
	case s.loginSem <- struct{}{}:
	case <-r.Context().Done():
		s.limiter.End(ip, auth.LoginCanceled)
		return ip, nil, false
	}
	return ip, &res, true
}

// finishThrottle 释放并发槽并更新限流结果。
func (s *Server) finishThrottle(ip string, result *auth.LoginResult) {
	if result == nil {
		return
	}
	<-s.loginSem
	s.limiter.End(ip, *result)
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
	if s.envAuth.setupTokenTooShort {
		writeError(w, http.StatusForbidden, fmt.Sprintf("STRM_GEN_SETUP_TOKEN 长度至少为 %d 位", minSetupTokenLen))
		return
	}
	ip, result, ok := s.throttleAuthRequest(w, r, "初始化令牌校验失败次数过多")
	if !ok {
		return
	}
	released := false
	release := func() {
		if !released {
			released = true
			s.finishThrottle(ip, result)
		}
	}
	defer release()
	if r.Context().Err() != nil {
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(req.SetupToken)), []byte(s.envAuth.setupToken)) != 1 {
		*result = auth.LoginFailed
		writeError(w, http.StatusForbidden, "初始化令牌不正确")
		return
	}
	*result = auth.LoginSucceeded
	// 令牌校验完成后立即释放并发槽，避免后续 PBKDF2 与落盘长时间占用登录并发容量。
	release()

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

	ip := s.clientIP(r)
	if ok, wait := s.limiter.TryBegin(ip); !ok {
		sec := max(int(wait.Seconds()), 1)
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
	if !s.canManageCredentials(r, st) {
		// 免认证模式下所有请求都被视为已认证，拒绝无初始化令牌的匿名凭据变更。
		s.rejectCredentialChange(w, r)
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
		// 改密页不提供「保持登录」选项，按登录未勾选 remember 的语义签发会话级 Cookie（≤12 小时）。
		ttlHours := min(updated.sessionHours, ephemeralSessionHR)
		token, err := s.sessions.Create(newUser, time.Duration(ttlHours)*time.Hour)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.setSessionCookie(w, r, token, 0)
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

	if st.disabledMode && (req.Enabled != nil || req.APIKey != nil || req.SessionHours != nil) && !s.canManageCredentials(r, st) {
		// 免认证模式下所有请求都被视为已认证，禁止匿名修改认证策略、会话时长或 API Key。
		s.rejectCredentialChange(w, r)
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
