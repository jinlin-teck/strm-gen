package config

import (
	"path/filepath"
	"testing"
)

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
				ID:        "t2",
				SourceDir: "/nas/tv",
				TargetDir: "/media/movies/tv",
			},
		},
	}
	if err := cfg.Validate(); err == nil {
		t.Errorf("expected overlap error between t1 and t2, got nil")
	}
}
