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
			Mode:       config.ModeRawPath,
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
	treeData := []byte("|——media\n| |——a.mkv\n")
	_ = os.WriteFile(treeFile, treeData, 0o644)

	httpTreeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "treeuser" || p != "treepass" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write(treeData)
	}))
	defer httpTreeSrv.Close()

	var foreignToken string
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{
					"content": []any{
						map[string]any{"name": "a.mkv", "size": 100},
						map[string]any{"name": "export_2026_目录树.txt", "size": len(treeData), "sign": "tree-sign"},
					},
				},
			})
		case "/d/115/export_2026_目录树.txt":
			if r.URL.Query().Get("sign") != "tree-sign" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write(treeData)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer savedOpenList.Close()

	// 通过 HTTP 更新全局 Alist 配置
	wCfg := doReq(h, http.MethodGet, "/api/config", "", nil, nil)
	var cfg config.Config
	_ = json.Unmarshal(wCfg.Body.Bytes(), &cfg)
	cfg.Alist = config.AlistConfig{BaseURL: savedOpenList.URL, Token: "secret-alist-tok"}
	rawCfg, _ := json.Marshal(cfg)
	if wPut := doReq(h, http.MethodPut, "/api/config", string(rawCfg), nil, nil); wPut.Code != http.StatusOK {
		t.Fatalf("保存全局测试配置失败: %d %s", wPut.Code, wPut.Body.String())
	}

	// 1) 本地目录树探测成功 & 未匹配前缀报错
	wTree := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"tree_115","mode":"http_url","tree_file":`+jsonStr(treeFile)+`,"source_dir":"/media","public_url":"http://192.168.1.10:8090/media"}`,
		nil, nil)
	if wTree.Code != http.StatusOK || !strings.Contains(wTree.Body.String(), `"source_kind":"local"`) {
		t.Fatalf("本地 tree_115 测试端点异常: %d %s", wTree.Code, wTree.Body.String())
	}
	wBadPrefix := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"tree_115","tree_file":`+jsonStr(treeFile)+`,"source_dir":"/missing"}`,
		nil, nil)
	if wBadPrefix.Code != http.StatusBadRequest || !strings.Contains(wBadPrefix.Body.String(), "/missing") {
		t.Fatalf("应拒绝目录树中未匹配的前缀: %d %s", wBadPrefix.Code, wBadPrefix.Body.String())
	}

	// 2) HTTP 目录树带鉴权探测成功
	wHTTPTree := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"tree_115","tree_file":`+jsonStr(httpTreeSrv.URL+"/tree.txt")+`,"source_dir":"/media","http_auth":{"username":"treeuser","password":"treepass"}}`,
		nil, nil)
	if wHTTPTree.Code != http.StatusOK || !strings.Contains(wHTTPTree.Body.String(), `"source_kind":"http"`) {
		t.Fatalf("HTTP tree_115 测试端点异常: %d %s", wHTTPTree.Code, wHTTPTree.Body.String())
	}

	// 3) openlist:// 目录树复用已保存 Alist 连接自动挑最新并带签名下载
	wOLTree := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"tree_115","tree_file":"openlist:///115/export_*_目录树.txt","source_dir":"/media","use_saved":true}`,
		nil, nil)
	if wOLTree.Code != http.StatusOK || !strings.Contains(wOLTree.Body.String(), `"source_kind":"openlist"`) {
		t.Fatalf("openlist:// tree_115 测试端点异常: %d %s", wOLTree.Code, wOLTree.Body.String())
	}

	// 3.1) tree_115 http_url 模式缺/非法 public_url、仅填 password 的 http_auth 及非法 openlist base_url 均应拒绝
	wMissingPub := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"tree_115","mode":"http_url","tree_file":`+jsonStr(treeFile)+`,"source_dir":"/media","public_url":""}`,
		nil, nil)
	if wMissingPub.Code != http.StatusBadRequest || !strings.Contains(wMissingPub.Body.String(), "public_url") {
		t.Fatalf("tree_115 http_url 缺少 public_url 应报错: %d %s", wMissingPub.Code, wMissingPub.Body.String())
	}
	wQueryPub := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"tree_115","mode":"http_url","tree_file":`+jsonStr(treeFile)+`,"source_dir":"/media","public_url":"http://192.168.1.10:8090/media?token=1"}`,
		nil, nil)
	if wQueryPub.Code != http.StatusBadRequest || !strings.Contains(wQueryPub.Body.String(), "public_url") {
		t.Fatalf("tree_115 http_url 带查询串 public_url 应报错: %d %s", wQueryPub.Code, wQueryPub.Body.String())
	}
	wBadAuth := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"tree_115","tree_file":`+jsonStr(treeFile)+`,"source_dir":"/media","http_auth":{"password":"only"}}`,
		nil, nil)
	if wBadAuth.Code != http.StatusBadRequest || !strings.Contains(wBadAuth.Body.String(), "http_auth.username") {
		t.Fatalf("仅填 http_auth.password 应报错: %d %s", wBadAuth.Code, wBadAuth.Body.String())
	}
	wBadBase := doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"tree_115","tree_file":"openlist:///115/export_*_目录树.txt","source_dir":"/media","base_url":"ftp://bad.example","token":"tok"}`,
		nil, nil)
	if wBadBase.Code != http.StatusBadRequest || !strings.Contains(wBadBase.Body.String(), "base_url") {
		t.Fatalf("openlist:// 非法 base_url 应报错: %d %s", wBadBase.Code, wBadBase.Body.String())
	}

	// 4) 不同源的第三方 URL + use_saved=true 不得发送已保存 Alist Token
	_ = doReq(h, http.MethodPost, "/api/sources/test",
		`{"source_type":"openlist","base_url":`+jsonStr(foreign.URL)+`,"use_saved":true}`, nil, nil)
	if foreignToken != "" {
		t.Fatalf("use_saved=true 不得向非配置主机发送已保存 Token: %q", foreignToken)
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

func TestDisabledModeBlocksAnonymousCredentialChanges(t *testing.T) {
	srv, _, a := newTestServerWithAuth(t)
	h := srv.Handler()

	wSkip := doReq(h, http.MethodPost, "/api/auth/setup", `{"disable":true,"setup_token":"`+testSetupToken+`"}`, nil, nil)
	if wSkip.Code != http.StatusOK {
		t.Fatalf("跳过认证初始化失败: %d %s", wSkip.Code, wSkip.Body.String())
	}

	ws := doReq(h, http.MethodGet, "/api/auth/status", "", nil, nil)
	var st map[string]any
	_ = json.Unmarshal(ws.Body.Bytes(), &st)
	if st["disabled_mode"] != true || st["setup_token_required"] != true {
		t.Fatalf("免认证模式状态字段异常: %s", ws.Body.String())
	}

	// 匿名请求不得植入密码、设置 API Key 或切换认证开关
	if w := doReq(h, http.MethodPost, "/api/auth/password", `{"username":"attacker","new_password":"injected-password"}`, nil, nil); w.Code != http.StatusForbidden {
		t.Fatalf("免认证模式匿名改密应返回 403，实际 %d %s", w.Code, w.Body.String())
	}
	if w := doReq(h, http.MethodPut, "/api/auth/settings", `{"api_key":"sgk_injected"}`, nil, nil); w.Code != http.StatusForbidden {
		t.Fatalf("免认证模式匿名设置 API Key 应返回 403，实际 %d %s", w.Code, w.Body.String())
	}
	if w := doReq(h, http.MethodPut, "/api/auth/settings", `{"session_hours":24}`, nil, nil); w.Code != http.StatusForbidden {
		t.Fatalf("免认证模式匿名修改会话时长应返回 403，实际 %d %s", w.Code, w.Body.String())
	}
	if a.Config().Server.Auth.PasswordHash != "" || a.Config().Server.Auth.APIKey != "" || (a.Config().Server.Auth.Enabled == nil || *a.Config().Server.Auth.Enabled) {
		t.Fatalf("匿名请求不应修改认证配置: %+v", a.Config().Server.Auth)
	}

	// 携带正确初始化令牌时允许变更，且后续可重新启用认证并登录
	hdr := map[string]string{"X-Setup-Token": testSetupToken}
	if w := doReq(h, http.MethodPost, "/api/auth/password", `{"username":"admin","new_password":"new-password-1"}`, nil, hdr); w.Code != http.StatusOK {
		t.Fatalf("携带初始化令牌改密应成功: %d %s", w.Code, w.Body.String())
	}
	if w := doReq(h, http.MethodPut, "/api/auth/settings", `{"enabled":true,"api_key":"sgk_setup_key"}`, nil, hdr); w.Code != http.StatusOK {
		t.Fatalf("携带初始化令牌启用认证应成功: %d %s", w.Code, w.Body.String())
	}
	if w := doReq(h, http.MethodPost, "/api/auth/login", `{"username":"admin","password":"new-password-1"}`, nil, nil); w.Code != http.StatusOK {
		t.Fatalf("启用认证后新密码应可登录: %d %s", w.Code, w.Body.String())
	}
	if w := doReq(h, http.MethodGet, "/api/tasks", "", nil, map[string]string{"Authorization": "Bearer sgk_setup_key"}); w.Code != http.StatusOK {
		t.Fatalf("新 API Key 应可鉴权: %d %s", w.Code, w.Body.String())
	}
}

func TestSetupTokenRateLimitedAndLengthChecked(t *testing.T) {
	t.Run("过短令牌被拒绝", func(t *testing.T) {
		_, _, a := newTestServerWithAuth(t)
		t.Setenv("STRM_GEN_SETUP_TOKEN", "short-token")
		srv := New(a)
		ws := doReq(srv.Handler(), http.MethodGet, "/api/auth/status", "", nil, nil)
		if !strings.Contains(ws.Body.String(), `"setup_token_too_short":true`) || !strings.Contains(ws.Body.String(), `"setup_token_configured":false`) {
			t.Fatalf("过短令牌状态字段异常: %s", ws.Body.String())
		}
		w := doReq(srv.Handler(), http.MethodPost, "/api/auth/setup", `{"disable":true,"setup_token":"short-token"}`, nil, nil)
		if w.Code != http.StatusForbidden {
			t.Fatalf("过短初始化令牌不得用于初始化，实际 %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("错误令牌触发限流", func(t *testing.T) {
		srv, _, _ := newTestServerWithAuth(t)
		h := srv.Handler()
		for i := 0; i < 10; i++ {
			w := doReq(h, http.MethodPost, "/api/auth/setup", `{"disable":true,"setup_token":"wrong-token"}`, nil, nil)
			if w.Code != http.StatusForbidden {
				t.Fatalf("第 %d 次错误令牌应返回 403，实际 %d", i+1, w.Code)
			}
		}
		w := doReq(h, http.MethodPost, "/api/auth/setup", `{"disable":true,"setup_token":"wrong-token"}`, nil, nil)
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("连续错误令牌应触发限流 429，实际 %d %s", w.Code, w.Body.String())
		}
	})
}

func TestClientIPTrustedProxy(t *testing.T) {
	srv, _, _ := newTestServerWithAuth(t)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	req.RemoteAddr = "192.168.1.50:1234"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := srv.clientIP(req); got != "192.168.1.50" {
		t.Fatalf("未配置可信代理时不应采信 X-Forwarded-For: %q", got)
	}

	srv.envAuth.trustedProxies = parseTrustedProxies("127.0.0.1,10.0.0.0/8")
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.9, 10.1.2.3")
	if got := srv.clientIP(req); got != "203.0.113.9" {
		t.Fatalf("可信代理应取最右侧非代理 IP: %q", got)
	}

	req.RemoteAddr = "10.1.2.3:4321"
	req.Header.Del("X-Forwarded-For")
	req.Header.Set("X-Real-IP", "198.51.100.7")
	if got := srv.clientIP(req); got != "198.51.100.7" {
		t.Fatalf("可信代理应回退 X-Real-IP: %q", got)
	}

	req.RemoteAddr = "192.168.1.50:1234"
	req.Header.Set("X-Real-IP", "198.51.100.7")
	if got := srv.clientIP(req); got != "192.168.1.50" {
		t.Fatalf("不可信来源不得使用 X-Real-IP: %q", got)
	}

	// IPv4-mapped IPv6 CIDR 需要规范化为等价 IPv4 前缀才能匹配 Unmap 后的对端地址
	srv.envAuth.trustedProxies = parseTrustedProxies("::ffff:192.168.1.0/120")
	req.RemoteAddr = "[::ffff:192.168.1.5]:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.8")
	if got := srv.clientIP(req); got != "198.51.100.8" {
		t.Fatalf("IPv4-mapped CIDR 应识别可信代理并取 XFF: %q", got)
	}
}

func TestPasswordChangeIssuesEphemeralCookie(t *testing.T) {
	srv, _, _ := newTestServerWithAuth(t)
	h := srv.Handler()
	setup := doReq(h, http.MethodPost, "/api/auth/setup", `{"password":"old-password","setup_token":"`+testSetupToken+`"}`, nil, nil)
	if setup.Code != http.StatusOK {
		t.Fatalf("初始化失败: %d %s", setup.Code, setup.Body.String())
	}
	// 先把 session_hours 调大，确保服务端确实按会话级 Cookie 的 ≤12h 上限裁剪 TTL
	if wCfg := doReq(h, http.MethodPut, "/api/auth/settings", `{"session_hours":168}`, setup.Result().Cookies(), nil); wCfg.Code != http.StatusOK {
		t.Fatalf("设置会话时长失败: %d %s", wCfg.Code, wCfg.Body.String())
	}
	before := time.Now()
	w := doReq(h, http.MethodPost, "/api/auth/password", `{"current_password":"old-password","new_password":"new-password"}`, setup.Result().Cookies(), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("改密失败: %d %s", w.Code, w.Body.String())
	}
	var sessionCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil || sessionCookie.MaxAge != 0 {
		t.Fatalf("改密后应签发会话级 Cookie（MaxAge=0，≤12h），实际 %+v", sessionCookie)
	}
	exp, ok := srv.sessions.ExpiresAt(sessionCookie.Value)
	if !ok {
		t.Fatal("改密后会话应存在于会话表")
	}
	if maxExp := before.Add(12*time.Hour + time.Minute); exp.After(maxExp) {
		t.Fatalf("改密后会话 TTL 应不超过 12 小时，expiresAt=%v", exp)
	}
	if wCheck := doReq(h, http.MethodGet, "/api/tasks", "", []*http.Cookie{sessionCookie}, nil); wCheck.Code != http.StatusOK {
		t.Fatalf("改密后的会话应可访问受保护接口: %d", wCheck.Code)
	}
}
