package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestInvalidConnectionURLDoesNotRevealCredentials(t *testing.T) {
	const rawURL = "https://test-user:test-password@example.invalid:bad-port/?sign=test-signature"
	for _, cfg := range []Config{
		{Alist: AlistConfig{BaseURL: rawURL}},
		{CD2: CD2Config{WebDAVURL: rawURL}},
	} {
		cfg.Normalize()
		err := cfg.Validate()
		if err == nil || strings.Contains(err.Error(), "test-user") || strings.Contains(err.Error(), "test-password") || strings.Contains(err.Error(), "test-signature") {
			t.Fatal("错误地址必须返回校验错误并隐藏凭据")
		}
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
				Mode:       ModeLocalPath,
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
		CD2:   CD2Config{WebDAVURL: " 192.168.1.10:19798/dav/// "},
		Tasks: []TaskConfig{
			{
				ID:        "movie",
				SourceDir: " /nas/movies/ ",
				TargetDir: " /media/movies/ ",
			},
		},
	}
	cfg.Normalize()
	if cfg.Alist.BaseURL != "https://alist.example.com" {
		t.Fatalf("BaseURL = %q, want https://alist.example.com", cfg.Alist.BaseURL)
	}
	if cfg.CD2.WebDAVURL != "https://192.168.1.10:19798/dav" {
		t.Fatalf("CD2.WebDAVURL = %q", cfg.CD2.WebDAVURL)
	}
	if cfg.Tasks[0].SourceType != SourceOpenList || cfg.Tasks[0].Mode != ModeAlistURL {
		t.Fatalf("默认 source_type/mode 错误: %+v", cfg.Tasks[0])
	}
	if cfg.Tasks[0].SourceDir != "/nas/movies" {
		t.Fatalf("SourceDir = %q, want /nas/movies", cfg.Tasks[0].SourceDir)
	}
	if cfg.Tasks[0].TargetDir != "/media/movies" {
		t.Fatalf("TargetDir = %q, want /media/movies", cfg.Tasks[0].TargetDir)
	}
}

func TestOnDemandGlobalValidationAndMultiSource(t *testing.T) {
	// 1) 纯 local_fs 任务无需填写 Alist 或 CD2 配置
	cfg := &Config{
		Server: ServerConfig{Listen: ":8080"},
		Tasks: []TaskConfig{
			{
				ID:         "nas",
				SourceType: SourceLocalFS,
				SourceDir:  "/mnt/nas/movies",
				TargetDir:  "/opt/strm/movies",
				Mode:       ModeHTTPURL,
				HTTPPrefix: "http://192.168.1.20:8090/movies",
			},
			{
				ID:         "nas-local",
				SourceType: SourceLocalFS,
				SourceDir:  "/mnt/nas/tv",
				TargetDir:  "/opt/strm/tv",
				Mode:       ModeLocalPath,
			},
		},
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("纯 local_fs 配置应通过校验，实际: %v", err)
	}
	if cfg.Tasks[1].Mode != ModeLocalPath {
		t.Fatalf("local_fs 的 local_path 不应被映射为 path_replace，实际: %q", cfg.Tasks[1].Mode)
	}

	// 2) 仅禁用 openlist 任务时也不要求 alist.token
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

	// 3) 启用 tree_115 + cd2_webdav 且未配置 public_url 时要求 cd2.webdav_url
	cfg.Tasks = append(cfg.Tasks, TaskConfig{
		ID:           "tree",
		SourceType:   SourceTree115,
		TreeFile:     "/mnt/115/*_目录树.txt",
		SourceDir:    "/media/电影",
		TargetDir:    "/opt/strm/115",
		Mode:         ModeCD2WebDAV,
		WebDAVPrefix: "/115/media/电影",
	})
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "cd2.webdav_url") {
		t.Fatalf("缺少 cd2.webdav_url 时应报错，实际: %v", err)
	}
	cfg.CD2.WebDAVURL = "http://192.168.1.10:19798/dav"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("补全 cd2.webdav_url 后应通过校验: %v", err)
	}

	// 4) tree_115 mount_path 要求绝对 mount_root
	cfg.Tasks[3] = TaskConfig{
		ID:         "tree-mount",
		SourceType: SourceTree115,
		TreeFile:   "/mnt/115/tree.txt",
		SourceDir:  "/media",
		TargetDir:  "/opt/strm/115-mount",
		Mode:       ModeMountPath,
		MountRoot:  "relative/path",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("mount_path 相对 mount_root 应报错")
	}

	// 5) 非法密码哈希应被拒绝
	cfg.Server.Auth.PasswordHash = "not-a-valid-hash"
	if err := cfg.Validate(); err == nil {
		t.Fatal("非法 password_hash 应报错")
	}

	// 6) min_videos_for_delete 为负数应在 Normalize 后仍被 Validate 拒绝
	cfg.Server.Auth.PasswordHash = ""
	cfg.Tasks[3] = TaskConfig{
		ID:                 "neg-guard",
		SourceType:         SourceLocalFS,
		SourceDir:          "/mnt/nas/x",
		TargetDir:          "/opt/strm/neg",
		Mode:               ModeLocalPath,
		MinVideosForDelete: -3,
	}
	cfg.Normalize()
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "min_videos_for_delete") {
		t.Fatalf("负数 min_videos_for_delete 应被拒绝，实际: %v", err)
	}
}
