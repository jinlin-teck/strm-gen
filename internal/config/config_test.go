package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestInvalidConnectionURLDoesNotRevealCredentials(t *testing.T) {
	const rawURL = "https://test-user:test-password@example.invalid:bad-port/?sign=test-signature"
	cfg := Config{Alist: AlistConfig{BaseURL: rawURL}}
	cfg.Normalize()
	err := cfg.Validate()
	if err == nil || strings.Contains(err.Error(), "test-user") || strings.Contains(err.Error(), "test-password") || strings.Contains(err.Error(), "test-signature") {
		t.Fatal("错误地址必须返回校验错误并隐藏凭据")
	}
}

func TestPathOverlap(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"/a/b", "/a/b", true},
		{"/a/b", "/a/b/c", true},
		{"/a/b/c", "/a/b", true},
		{"/a/b", "/a/bc", false},
		{"/a/bc", "/a/b", false},
		{"/media/strm", "/media/strm2", false},
		{"/", "/media/movies", true},
		{"/media/movies", "/", true},
		{"/", "/", true},
	}
	for _, tc := range tests {
		if got := pathOverlap(tc.a, tc.b); got != tc.want {
			t.Errorf("pathOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestValidatePaths(t *testing.T) {
	cfg := &Config{
		Server: ServerConfig{Listen: ":8080"},
		Alist:  AlistConfig{BaseURL: "https://alist.example.com", Token: "tok"},
		Tasks: []TaskConfig{
			{
				ID:        "t1",
				SourceDir: "no-slash",
				TargetDir: "/media/movies",
			},
		},
	}
	if err := cfg.Validate(); err == nil {
		t.Errorf("expected error for SourceDir without leading slash, got nil")
	}

	cfg.Tasks[0].SourceDir = "/nas/movies"
	cfg.Tasks[0].TargetDir = "relative/target"
	if err := cfg.Validate(); err == nil {
		t.Errorf("expected error for relative TargetDir, got nil")
	}

	absTarget, _ := filepath.Abs("/media/movies")
	cfg.Tasks[0].TargetDir = absTarget
	if err := cfg.Validate(); err != nil {
		t.Errorf("expected valid config, got %v", err)
	}
}

func TestSyncDeleteOverlap(t *testing.T) {
	cfg := &Config{
		Server: ServerConfig{Listen: ":8080"},
		Alist:  AlistConfig{BaseURL: "https://alist.example.com", Token: "tok"},
		Tasks: []TaskConfig{
			{
				ID:         "t1",
				SourceDir:  "/nas/movies",
				TargetDir:  "/media/movies",
				SyncDelete: true,
			},
			{
				ID:         "t2",
				SourceType: SourceLocalFS,
				SourceDir:  "/mnt/nas/tv",
				TargetDir:  "/media/movies/tv",
				Mode:       ModeRawPath,
			},
		},
	}
	if err := cfg.Validate(); err == nil {
		t.Errorf("expected cross-source overlap error between t1 and t2, got nil")
	}
}

func TestValidateRejectsRootTargetAndBadIDsAndURL(t *testing.T) {
	base := func() *Config {
		return &Config{
			Server: ServerConfig{Listen: ":8080"},
			Alist:  AlistConfig{BaseURL: "https://alist.example.com", Token: "tok"},
			Tasks: []TaskConfig{
				{ID: "movie", SourceDir: "/movies", TargetDir: "/media/movies"},
			},
		}
	}

	c := base()
	c.Tasks[0].TargetDir = "/"
	if err := c.Validate(); err == nil {
		t.Errorf("expected error for root target_dir")
	}

	for _, badID := range []string{"a/b", `a\b`, ".", "..", " movie", "movie "} {
		c := base()
		c.Tasks[0].ID = badID
		if err := c.Validate(); err == nil {
			t.Errorf("expected error for task id %q", badID)
		}
	}

	for _, badURL := range []string{"ftp://alist.example.com", "http://", "https://"} {
		c := base()
		c.Alist.BaseURL = badURL
		if err := c.Validate(); err == nil {
			t.Errorf("expected error for base_url %q", badURL)
		}
	}
}

func TestNormalizePathsAndBaseURL(t *testing.T) {
	cfg := &Config{
		Alist: AlistConfig{BaseURL: "  alist.example.com///  ", Token: "tok"},
		Tasks: []TaskConfig{
			{
				ID:        "movie",
				SourceDir: " /nas/movies/ ",
				TargetDir: " /media/movies/ ",
				Mode:      "local_path",
				URLPrefix: "https://alist.example.com/d/nas",
			},
		},
	}
	cfg.Normalize()
	if cfg.Alist.BaseURL != "https://alist.example.com" {
		t.Fatalf("BaseURL = %q, want https://alist.example.com", cfg.Alist.BaseURL)
	}
	if cfg.Tasks[0].SourceType != SourceOpenList || cfg.Tasks[0].Mode != ModePathReplace {
		t.Fatalf("openlist 旧 local_path 兼容映射异常: %+v", cfg.Tasks[0])
	}
	if cfg.Tasks[0].SourceDir != "/nas/movies" {
		t.Fatalf("SourceDir = %q, want /nas/movies", cfg.Tasks[0].SourceDir)
	}
	if cfg.Tasks[0].TargetDir != "/media/movies" {
		t.Fatalf("TargetDir = %q, want /media/movies", cfg.Tasks[0].TargetDir)
	}
}

func TestOnDemandGlobalValidationAndMultiSource(t *testing.T) {
	// 1) 纯 local_fs 与本地/HTTP 目录树任务无需填写 Alist 配置
	cfg := &Config{
		Server: ServerConfig{Listen: ":8080"},
		Tasks: []TaskConfig{
			{
				ID:         "nas-http",
				SourceType: SourceLocalFS,
				SourceDir:  "/mnt/nas/movies",
				TargetDir:  "/opt/strm/movies",
				Mode:       ModeHTTPURL,
				PublicURL:  "http://192.168.1.20:8090/movies",
			},
			{
				ID:         "nas-raw",
				SourceType: SourceLocalFS,
				SourceDir:  "/mnt/nas/tv",
				TargetDir:  "/opt/strm/tv",
				Mode:       ModeRawPath,
			},
			{
				ID:         "nas-replace",
				SourceType: SourceLocalFS,
				SourceDir:  "/mnt/nas/anime",
				TargetDir:  "/opt/strm/anime",
				Mode:       ModePathReplace,
				PrefixTo:   "/media/anime",
			},
			{
				ID:         "tree-http",
				SourceType: SourceTree115,
				TreeFile:   "http://192.168.1.10:8090/tree.txt",
				HTTPAuth:   &HTTPAuthConfig{Username: "  ", Header: "   "},
				SourceDir:  "/media/电影",
				TargetDir:  "/opt/strm/115-http",
				Mode:       ModeHTTPURL,
				PublicURL:  "http://192.168.1.10:19798/dav/115/电影",
			},
			{
				ID:         "tree-replace",
				SourceType: SourceTree115,
				TreeFile:   "/mnt/115/*_目录树.txt",
				SourceDir:  "/media/纪录片",
				TargetDir:  "/opt/strm/115-doc",
				Mode:       ModePathReplace,
				PrefixTo:   "/mnt/115/media/纪录片",
			},
		},
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("纯 local_fs 与非 openlist:// 目录树配置应通过校验，实际: %v", err)
	}
	if cfg.Tasks[3].HTTPAuth != nil {
		t.Fatalf("空白 HTTPAuth 应归一化为 nil，实际: %+v", cfg.Tasks[3].HTTPAuth)
	}
	if cfg.Tasks[4].PathReplaceEncodeEnabled() {
		t.Fatal("tree_115 path_replace 指向本地路径时默认不应 URL 编码")
	}
	if !(&TaskConfig{SourceType: SourceTree115, Mode: ModePathReplace, PrefixTo: "http://192.168.1.10/dav"}).PathReplaceEncodeEnabled() {
		t.Fatal("tree_115 path_replace 指向 http:// 时默认应 URL 编码")
	}

	// 2) 仅禁用 openlist 任务时不要求 alist.token
	disabled := false
	cfg.Tasks = append(cfg.Tasks, TaskConfig{
		ID:         "disabled-alist",
		Enabled:    &disabled,
		SourceType: SourceOpenList,
		SourceDir:  "/movies",
		TargetDir:  "/opt/strm/disabled",
	})
	if err := cfg.Validate(); err != nil {
		t.Fatalf("禁用 openlist 任务不应强制要求 alist 配置: %v", err)
	}

	// 3) 启用 openlist:// 目录树任务时要求全局 alist.base_url 与 alist.token
	cfg.Tasks = append(cfg.Tasks, TaskConfig{
		ID:         "tree-ol",
		SourceType: SourceTree115,
		TreeFile:   "openlist:///115/目录树/*_目录树.txt",
		SourceDir:  "/media/电影",
		TargetDir:  "/opt/strm/115-ol",
		Mode:       ModeRawPath,
	})
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "alist.base_url") {
		t.Fatalf("启用 openlist:// 目录树且缺少 alist 配置时应报错，实际: %v", err)
	}
	cfg.Alist = AlistConfig{BaseURL: "https://alist.example.com", Token: "tok"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("补全 alist 配置后应通过校验: %v", err)
	}

	// 4) 非法 openlist:// 路径、换行符 header 与无效模式均应拒绝
	badTree := cfg.Tasks[len(cfg.Tasks)-1]
	badTree.TreeFile = "openlist://no-leading-slash.txt"
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	if err := cfg.Validate(); err == nil {
		t.Fatal("缺少前导 / 的 openlist:// 路径应被拒绝")
	}
	badTree.TreeFile = "openlist:///115/tree.txt"
	badTree.HTTPAuth = &HTTPAuthConfig{Header: "Bearer ok\r\nX-Injected: 1"}
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	if err := cfg.Validate(); err == nil {
		t.Fatal("包含换行符的 http_auth.header 应被拒绝")
	}
	badTree.HTTPAuth = &HTTPAuthConfig{Password: "only-pass"}
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	if err := cfg.Validate(); err == nil {
		t.Fatal("仅配置 http_auth.password 而无 username/header 时应被拒绝")
	}
	badTree.HTTPAuth = nil
	badTree.Mode = ModePathReplace
	badTree.PrefixTo = "http:///missing-host"
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	if err := cfg.Validate(); err == nil {
		t.Fatal("path_replace 模式下非法 HTTP prefix_to 应被拒绝")
	}
	badTree.PrefixTo = "http://192.168.1.10:8090/media?token=1"
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	if err := cfg.Validate(); err == nil {
		t.Fatal("path_replace 模式下带查询串的 HTTP prefix_to 应被拒绝")
	}
	badTree.PrefixTo = "/mnt/115/media"
	badTree.URLPrefix = "/other"
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	if err := cfg.Validate(); err == nil {
		t.Fatal("path_replace 模式下与 source_dir 不匹配的 url_prefix 应被拒绝")
	}
	badTree.URLPrefix = "/media/"
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("path_replace 模式下合法祖先 url_prefix 应通过校验: %v", err)
	}
	if cfg.Tasks[len(cfg.Tasks)-1].URLPrefix != "/media" {
		t.Fatalf("Normalize 应规范化 tree_115 url_prefix 末尾斜杠，实际: %q", cfg.Tasks[len(cfg.Tasks)-1].URLPrefix)
	}
	badTree = cfg.Tasks[len(cfg.Tasks)-1]
	badTree.Mode = ModeHTTPURL
	badTree.URLPrefix = ""
	badTree.PrefixTo = ""
	badTree.PublicURL = "http://192.168.1.10:8090/media#frag"
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	if err := cfg.Validate(); err == nil {
		t.Fatal("http_url 模式下带片段 # 的 public_url 应被拒绝")
	}
	// 开启伴生下载 + http_auth 时，HTTP 目录树与异源 HTTP 输出前缀应被拒绝；同源或关闭伴生下载时允许
	badTree.TreeFile = "http://192.168.1.10:8090/tree.txt"
	badTree.Mode = ModeHTTPURL
	badTree.PrefixTo = ""
	badTree.PublicURL = "http://192.168.1.10:19798/dav/115"
	badTree.HTTPAuth = &HTTPAuthConfig{Header: "Bearer secret"}
	badTree.Download = DownloadConfig{Enable: true, Subtitle: true}
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	if err := cfg.Validate(); err == nil {
		t.Fatal("开启伴生下载且配置 http_auth 时，HTTP 目录树与异源 public_url 应被拒绝")
	}
	badTree.PublicURL = "http://192.168.1.10:8090/media"
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	if err := cfg.Validate(); err != nil {
		t.Fatalf("同源 HTTP 目录树与 public_url 应通过校验: %v", err)
	}
	badTree.PublicURL = "http://192.168.1.10:19798/dav/115"
	badTree.Download.Enable = false
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	if err := cfg.Validate(); err != nil {
		t.Fatalf("未开启伴生下载时异源 public_url 应通过校验: %v", err)
	}

	// 5) 非法密码哈希应被拒绝
	badTree.HTTPAuth = nil
	cfg.Tasks[len(cfg.Tasks)-1] = badTree
	cfg.Server.Auth.PasswordHash = "not-a-valid-hash"
	if err := cfg.Validate(); err == nil {
		t.Fatal("非法 password_hash 应报错")
	}

	// 6) min_videos_for_delete 为负数应在 Normalize 后仍被 Validate 拒绝
	cfg.Server.Auth.PasswordHash = ""
	cfg.Tasks[len(cfg.Tasks)-1] = TaskConfig{
		ID:                 "neg-guard",
		SourceType:         SourceLocalFS,
		SourceDir:          "/mnt/nas/x",
		TargetDir:          "/opt/strm/neg",
		Mode:               ModeRawPath,
		MinVideosForDelete: -3,
	}
	cfg.Normalize()
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "min_videos_for_delete") {
		t.Fatalf("负数 min_videos_for_delete 应被拒绝，实际: %v", err)
	}
}

func TestExampleConfigValid(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("读取 config.example.yaml 失败: %v", err)
	}
	cfg := &Config{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		t.Fatalf("config.example.yaml 解析失败: %v", err)
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config.example.yaml 校验失败: %v", err)
	}
}
