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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"strm-gen/internal/app"
	"strm-gen/internal/config"
)

const testSetupToken = "synthetic-initialization-token"

func newTestServerWithAuth(t *testing.T) (*Server, string, *app.App) {
	t.Helper()
	t.Setenv("STRM_GEN_SETUP_TOKEN", testSetupToken)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	nasDir := filepath.Join(dir, "nas")
	_ = os.MkdirAll(nasDir, 0o755)
	_ = os.WriteFile(filepath.Join(nasDir, "movie.mkv"), []byte("x"), 0o644)

	cfg := &config.Config{
		Server: config.ServerConfig{Listen: ":8080"},
		Tasks: []config.TaskConfig{{
			ID:         "nas",
			SourceType: config.SourceLocalFS,
			SourceDir:  nasDir,
			TargetDir:  filepath.Join(dir, "out"),
			Mode:       config.ModeLocalPath,
		}},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(cfgPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return New(a), cfgPath, a
}

func doReq(h http.Handler, method, path, body string, cookies []*http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	var rBody io.Reader
	if body != "" {
		rBody = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rBody)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.RemoteAddr = "127.0.0.1:12345"
	for _, c := range cookies {
		req.AddCookie(c)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestAuthSetupLoginPasswordAndAPIKeyLifecycle(t *testing.T) {
	srv, cfgPath, _ := newTestServerWithAuth(t)
	h := srv.Handler()

	// 1) 未初始化前，业务接口返回 401 setup_required，且带安全响应头
	w := doReq(h, http.MethodGet, "/api/tasks", "", nil, nil)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "setup_required") {
		t.Fatalf("未初始化应返回 401 setup_required，实际: %d %s", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Frame-Options") != "DENY" || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("安全响应头缺失: %+v", w.Header())
	}
	ws := doReq(h, http.MethodGet, "/api/auth/status", "", nil, nil)
	if ws.Code != http.StatusOK || !strings.Contains(ws.Body.String(), `"setup_required":true`) {
		t.Fatalf("auth/status 异常: %d %s", ws.Code, ws.Body.String())
	}

	// 2) 初始化自定义管理员并自动登录
	wSetup := doReq(h, http.MethodPost, "/api/auth/setup", `{"username":"customadmin","password":"secret-password","setup_token":"`+testSetupToken+`"}`, nil, nil)
	if wSetup.Code != http.StatusOK {
		t.Fatalf("setup 失败: %d %s", wSetup.Code, wSetup.Body.String())
	}
	cookies := wSetup.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("setup 后应签发会话 Cookie")
	}

	// 未登录访问 /api/auth/status 不得泄露自定义管理员用户名与元数据
	wsAnon := doReq(h, http.MethodGet, "/api/auth/status", "", nil, nil)
	if wsAnon.Code != http.StatusOK || strings.Contains(wsAnon.Body.String(), "customadmin") || strings.Contains(wsAnon.Body.String(), "has_api_key") {
		t.Fatalf("未认证状态不应泄露用户名或元数据: %s", wsAnon.Body.String())
	}

	// 重复 setup 应被拒绝
	if wDup := doReq(h, http.MethodPost, "/api/auth/setup", `{"username":"x","password":"secret-password","setup_token":"`+testSetupToken+`"}`, nil, nil); wDup.Code != http.StatusForbidden {
		t.Fatalf("重复 setup 应返回 403，实际 %d", wDup.Code)
	}

	// 3) 带 Cookie 访问受保护接口，且 GET /api/config 不泄露 password_hash
	wCfg := doReq(h, http.MethodGet, "/api/config", "", cookies, nil)
	if wCfg.Code != http.StatusOK {
		t.Fatalf("带 Cookie 获取配置失败: %d %s", wCfg.Code, wCfg.Body.String())
	}
	if strings.Contains(wCfg.Body.String(), "password_hash") || strings.Contains(wCfg.Body.String(), "pbkdf2") {
		t.Fatalf("GET /api/config 不得暴露 password_hash: %s", wCfg.Body.String())
	}

	// 4) 设置 API Key 后，PUT /api/config 即使携带篡改/空 server.auth 也不能绕过或抹除任何认证配置
	wSet := doReq(h, http.MethodPut, "/api/auth/settings", `{"api_key":"sgk_test_key_123"}`, cookies, nil)
	if wSet.Code != http.StatusOK {
		t.Fatalf("更新 API Key 失败: %d %s", wSet.Code, wSet.Body.String())
	}
	var cfgMap map[string]any
	_ = json.Unmarshal(wCfg.Body.Bytes(), &cfgMap)
	cfgMap["alist"].(map[string]any)["wait_time"] = 123
	cfgMap["server"].(map[string]any)["auth"] = map[string]any{"enabled": false, "api_key": "", "username": "attacker"}
	rawCfg, _ := json.Marshal(cfgMap)
	if wPut := doReq(h, http.MethodPut, "/api/config", string(rawCfg), cookies, nil); wPut.Code != http.StatusOK {
		t.Fatalf("PUT /api/config 失败: %d %s", wPut.Code, wPut.Body.String())
	}
	yamlBytes, _ := os.ReadFile(cfgPath)
	if !bytes.Contains(yamlBytes, []byte("pbkdf2$sha256$")) || !bytes.Contains(yamlBytes, []byte("sgk_test_key_123")) || bytes.Contains(yamlBytes, []byte("attacker")) {
		t.Fatalf("PUT /api/config 不得修改或抹除 server.auth:\n%s", yamlBytes)
	}
	wBearer := doReq(h, http.MethodGet, "/api/tasks", "", nil, map[string]string{"Authorization": "Bearer sgk_test_key_123"})
	if wBearer.Code != http.StatusOK {
		t.Fatalf("Bearer API Key 鉴权失败: %d %s", wBearer.Code, wBearer.Body.String())
	}

	// 5) 修改密码：校验旧密码，旧 Cookie 失效，新 Cookie 生效
	if wBad := doReq(h, http.MethodPost, "/api/auth/password", `{"current_password":"wrong","new_password":"new-password-1"}`, cookies, nil); wBad.Code != http.StatusForbidden {
		t.Fatalf("错误旧密码应返回 403，实际 %d", wBad.Code)
	}
	wPwd := doReq(h, http.MethodPost, "/api/auth/password", `{"current_password":"secret-password","username":"admin2","new_password":"new-password-1"}`, cookies, nil)
	if wPwd.Code != http.StatusOK {
		t.Fatalf("改密失败: %d %s", wPwd.Code, wPwd.Body.String())
	}
	newCookies := wPwd.Result().Cookies()
	if wOld := doReq(h, http.MethodGet, "/api/tasks", "", cookies, nil); wOld.Code != http.StatusUnauthorized {
		t.Fatalf("改密后旧会话应全部失效，实际 %d", wOld.Code)
	}
	if wNew := doReq(h, http.MethodGet, "/api/tasks", "", newCookies, nil); wNew.Code != http.StatusOK {
		t.Fatalf("改密后新会话应有效，实际 %d", wNew.Code)
	}

	// 6) 登出 + 并发错误密码限流（最多 10 次 401，其余 429）
	wOut := doReq(h, http.MethodPost, "/api/auth/logout", "", newCookies, nil)
	if wOut.Code != http.StatusOK {
		t.Fatalf("logout 失败: %d", wOut.Code)
	}
	if wAfterOut := doReq(h, http.MethodGet, "/api/tasks", "", newCookies, nil); wAfterOut.Code != http.StatusUnauthorized {
		t.Fatalf("登出后 Cookie 应失效，实际 %d", wAfterOut.Code)
	}

	var got401, got429 atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := doReq(h, http.MethodPost, "/api/auth/login", `{"username":"admin2","password":"wrong"}`, nil, nil)
			switch res.Code {
			case http.StatusUnauthorized:
				got401.Add(1)
			case http.StatusTooManyRequests:
				got429.Add(1)
			default:
				t.Errorf("意外登录状态码: %d", res.Code)
			}
		}()
	}
	wg.Wait()
	if got401.Load() > 10 || got429.Load() < 10 {
		t.Fatalf("并发登录未正确限流: 401=%d 429=%d", got401.Load(), got429.Load())
	}
}

func TestSetupRequiresConfiguredToken(t *testing.T) {
	srv, _, a := newTestServerWithAuth(t)
	for _, body := range []string{
		`{"username":"admin","password":"test-password"}`,
		`{"disable":true,"setup_token":"wrong"}`,
	} {
		w := doReq(srv.Handler(), http.MethodPost, "/api/auth/setup", body, nil, nil)
		if w.Code != http.StatusForbidden {
			t.Fatalf("没有有效令牌应拒绝初始化: %d", w.Code)
		}
	}
	t.Setenv("STRM_GEN_SETUP_TOKEN", "")
	w := doReq(New(a).Handler(), http.MethodPost, "/api/auth/setup", `{"disable":true,"setup_token":"`+testSetupToken+`"}`, nil, nil)
	if w.Code != http.StatusForbidden || a.Config().Server.Auth.Enabled != nil {
		t.Fatalf("服务端未配置令牌时必须保持未初始化: %d", w.Code)
	}
}

type pausedRequestBody struct {
	io.Reader
	reading chan struct{}
	resume  <-chan struct{}
}

func (r *pausedRequestBody) Read(p []byte) (int, error) {
	select {
	case <-r.reading:
	default:
		close(r.reading)
	}
	<-r.resume
	return r.Reader.Read(p)
}

func TestPasswordChangeRejectsInFlightLogin(t *testing.T) {
	srv, _, _ := newTestServerWithAuth(t)
	h := srv.Handler()
	setup := doReq(h, http.MethodPost, "/api/auth/setup", `{"password":"old-password","setup_token":"`+testSetupToken+`"}`, nil, nil)
	if setup.Code != http.StatusOK {
		t.Fatalf("初始化失败: %d", setup.Code)
	}
	resume := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	body := &pausedRequestBody{
		Reader:  strings.NewReader(`{"username":"admin","password":"old-password"}`),
		reading: make(chan struct{}),
		resume:  resume,
	}
	login := httptest.NewRequest(http.MethodPost, "/api/auth/login", body)
	login.Header.Set("Content-Type", "application/json")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, login)
		done <- w
	}()
	select {
	case <-body.reading:
	case <-time.After(5 * time.Second):
		t.Fatal("登录请求未开始读取请求体")
	}
	changed := doReq(h, http.MethodPost, "/api/auth/password", `{"current_password":"old-password","new_password":"new-password"}`, setup.Result().Cookies(), nil)
	if changed.Code != http.StatusOK {
		t.Fatalf("改密失败: %d %s", changed.Code, changed.Body.String())
	}
	unblock()
	select {
	case w := <-done:
		if w.Code != http.StatusConflict || len(w.Result().Cookies()) != 0 {
			t.Fatalf("改密前开始的登录不应获得会话: %d", w.Code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("在途登录未结束")
	}
}

func TestConcurrentSetupNoTOCTOU(t *testing.T) {
	srv, _, _ := newTestServerWithAuth(t)
	h := srv.Handler()

	var okCount, forbidCount atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body := `{"username":"admin","password":"secret-password","setup_token":"` + testSetupToken + `"}`
			if idx%2 == 1 {
				body = `{"disable":true,"setup_token":"` + testSetupToken + `"}`
			}
			w := doReq(h, http.MethodPost, "/api/auth/setup", body, nil, nil)
			switch w.Code {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusForbidden:
				forbidCount.Add(1)
			default:
				t.Errorf("意外 setup 状态码: %d %s", w.Code, w.Body.String())
			}
		}(i)
	}
	wg.Wait()
	if okCount.Load() != 1 || forbidCount.Load() != 7 {
		t.Fatalf("并发 setup 应恰好成功 1 次、其余全 403，实际 ok=%d forbid=%d", okCount.Load(), forbidCount.Load())
	}
}

func TestEnvManagedFlagsGranularity(t *testing.T) {
	t.Setenv("STRM_GEN_AUTH_PASSWORD", "env-pass-123")
	srv, _, _ := newTestServerWithAuth(t)
	h := srv.Handler()

	wLogin := doReq(h, http.MethodPost, "/api/auth/login", `{"username":"admin","password":"env-pass-123"}`, nil, nil)
	if wLogin.Code != http.StatusOK {
		t.Fatalf("环境变量密码登录失败: %d %s", wLogin.Code, wLogin.Body.String())
	}
	cookies := wLogin.Result().Cookies()

	ws := doReq(h, http.MethodGet, "/api/auth/status", "", cookies, nil)
	var st map[string]any
	_ = json.Unmarshal(ws.Body.Bytes(), &st)
	if st["env_auth_managed"] != true || st["env_api_key"] != false {
		t.Fatalf("细粒度 env 标志异常: %+v", st)
	}
	// 仅托管密码时，仍允许通过 /api/auth/settings 配置持久化 API Key
	if wKey := doReq(h, http.MethodPut, "/api/auth/settings", `{"api_key":"sgk_local_key"}`, cookies, nil); wKey.Code != http.StatusOK {
		t.Fatalf("未设置 STRM_GEN_API_KEY 时应允许修改 API Key: %d %s", wKey.Code, wKey.Body.String())
	}
	if wDis := doReq(h, http.MethodPut, "/api/auth/settings", `{"enabled":false}`, cookies, nil); wDis.Code != http.StatusBadRequest {
		t.Fatalf("环境变量托管认证开关时应拒绝修改 enabled: %d", wDis.Code)
	}
}

func TestAuthSkipSetupAndSourcesTestEndpoint(t *testing.T) {
	srv, _, a := newTestServerWithAuth(t)
	h := srv.Handler()

	// 在引导页选择暂不启用认证
	wSkip := doReq(h, http.MethodPost, "/api/auth/setup", `{"disable":true,"setup_token":"`+testSetupToken+`"}`, nil, nil)
	if wSkip.Code != http.StatusOK {
		t.Fatalf("跳过认证初始化失败: %d %s", wSkip.Code, wSkip.Body.String())
	}
	if wTasks := doReq(h, http.MethodGet, "/api/tasks", "", nil, nil); wTasks.Code != http.StatusOK {
		t.Fatalf("关闭认证后应可直接访问 /api/tasks，实际 %d", wTasks.Code)
	}

	dir := t.TempDir()
	treeFile := filepath.Join(dir, "tree.txt")
	_ = os.WriteFile(treeFile, []byte("|——media\n| |——a.mkv\n"), 0o644)

	cd2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "davuser" || p != "davpass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusMultiStatus)
	}))
	defer cd2.Close()

	var foreignAuth, foreignToken string
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignAuth = r.Header.Get("Authorization")
		foreignToken = r.Header.Get("Authorization")
		if r.URL.Path == "/api/me" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"base_path": ""}})
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer foreign.Close()

	savedOpenList := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"base_path": ""}})
		case "/api/fs/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"content": []any{map[string]any{"name": "a.mkv"}}}})
		}
	}))
	defer savedOpenList.Close()

	// 先通过 HTTP 更新 CD2 与 Alist 配置，避免直接修改 shallow copy
	wCfg := doReq(h, http.MethodGet, "/api/config", "", nil, nil)
	var cfg config.Config
	_ = json.Unmarshal(wCfg.Body.Bytes(), &cfg)
	cfg.Alist = config.AlistConfig{BaseURL: savedOpenList.URL, Token: "secret-alist-tok"}
	cfg.CD2 = config.CD2Config{WebDAVURL: cd2.URL + "/dav", Username: "davuser", Password: "davpass"}
	rawCfg, _ := json.Marshal(cfg)
	if wPut := doReq(h, http.MethodPut, "/api/config", string(rawCfg), nil, nil); wPut.Code != http.StatusOK {
		t.Fatalf("保存全局测试配置失败: %d %s", wPut.Code, wPut.Body.String())
	}

	// 同源 saved 测试成功
	wTree := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"tree_115","mode":"cd2_webdav","tree_file":`+jsonStr(treeFile)+`,"source_dir":"/media","webdav_prefix":"/115","use_saved":true}`,
		nil, nil)
	if wTree.Code != http.StatusOK || !strings.Contains(wTree.Body.String(), "WebDAV") {
		t.Fatalf("tree_115 测试端点异常: %d %s", wTree.Code, wTree.Body.String())
	}
	wBadPrefix := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"tree_115","mode":"cd2_webdav","tree_file":`+jsonStr(treeFile)+`,"source_dir":"/missing","webdav_prefix":"/115","use_saved":true}`,
		nil, nil)
	if wBadPrefix.Code != http.StatusBadRequest || !strings.Contains(wBadPrefix.Body.String(), "/missing") {
		t.Fatalf("应拒绝目录树中未匹配的前缀: %d %s", wBadPrefix.Code, wBadPrefix.Body.String())
	}

	// 不同源的第三方 URL + use_saved=true 不得发送已保存 Alist Token 或 CD2 Basic Auth
	_ = doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"openlist","base_url":`+jsonStr(foreign.URL)+`,"use_saved":true}`, nil, nil)
	if foreignToken != "" {
		t.Fatalf("use_saved=true 不得向非配置主机发送已保存 Token: %q", foreignToken)
	}
	_ = doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"cd2","webdav_url":`+jsonStr(foreign.URL+"/dav")+`,"use_saved":true}`, nil, nil)
	if foreignAuth != "" {
		t.Fatalf("use_saved=true 不得向非配置主机发送已保存 Basic Auth: %q", foreignAuth)
	}

	// OpenList 携带 source_dir 时验证目录探测
	wOLDir := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"openlist","source_dir":"/movies","use_saved":true}`, nil, nil)
	if wOLDir.Code != http.StatusOK || !strings.Contains(wOLDir.Body.String(), "dir_entries") {
		t.Fatalf("openlist 带 source_dir 测试异常: %d %s", wOLDir.Code, wOLDir.Body.String())
	}

	// local_fs 正常目录与普通文件报错检查
	nasDir := a.Config().Tasks[0].SourceDir
	wFS := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"local_fs","source_dir":`+jsonStr(nasDir)+`}`, nil, nil)
	if wFS.Code != http.StatusOK || !strings.Contains(wFS.Body.String(), `"sentinel_configured":false`) || strings.Contains(wFS.Body.String(), `"sentinel_ok"`) {
		t.Fatalf("local_fs 测试端点异常: %d %s", wFS.Code, wFS.Body.String())
	}
	wNotDir := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"local_fs","source_dir":`+jsonStr(treeFile)+`}`, nil, nil)
	if wNotDir.Code != http.StatusBadRequest || strings.Contains(wNotDir.Body.String(), "%!w") {
		t.Fatalf("非目录路径报错异常: %d %s", wNotDir.Code, wNotDir.Body.String())
	}
}

func jsonStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
