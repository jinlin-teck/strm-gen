package strm

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"openlist-strm/internal/config"
)

func TestSkipFile(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"@eaDir", true},
		{"@eadir", true},
		{"Thumbs.db", true},
		{".DS_Store", true},
		{".ds_store", true},
		{"._movie.mp4", true},
		{"._something", true},
		{"movie.mp4", false},
		{"movie.nfo", false},
	}
	for _, tc := range tests {
		if got := skipFile(tc.name); got != tc.want {
			t.Errorf("skipFile(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCheckURLPrefix(t *testing.T) {
	baseURL := "https://alist.example.com"
	if err := checkURLPrefix(baseURL, "https://alist.example.com/d"); err != nil {
		t.Errorf("expected valid prefix, got %v", err)
	}
	if err := checkURLPrefix(baseURL, "https://alist.example.com/d/media"); err != nil {
		t.Errorf("expected valid prefix, got %v", err)
	}
	if err := checkURLPrefix(baseURL, "https://other.example.com/d"); err == nil {
		t.Errorf("expected error for mismatch prefix, got nil")
	}
}

func TestIsPathTraversal(t *testing.T) {
	tests := []struct {
		rel  string
		want bool
	}{
		{"..", true},
		{filepath.Join("..", "foo"), true},
		{"..foo", false},
		{"foo", false},
		{filepath.Join("foo", "bar"), false},
	}
	for _, tc := range tests {
		if got := isPathTraversal(tc.rel); got != tc.want {
			t.Errorf("isPathTraversal(%q) = %v, want %v", tc.rel, got, tc.want)
		}
	}
}

func TestCleanEmptyDirsSafety(t *testing.T) {
	log := slog.Default()
	cleanEmptyDirs("/", log)
	cleanEmptyDirs(".", log)
	cleanEmptyDirs("", log)

	tmpDir := t.TempDir()
	emptySub := filepath.Join(tmpDir, "a", "b", "c")
	if err := os.MkdirAll(emptySub, 0o755); err != nil {
		t.Fatal(err)
	}
	fileSub := filepath.Join(tmpDir, "a", "keep")
	if err := os.MkdirAll(fileSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fileSub, "file.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	cleanEmptyDirs(tmpDir, log)

	if _, err := os.Stat(emptySub); !os.IsNotExist(err) {
		t.Errorf("emptySub %q should have been removed", emptySub)
	}
	if _, err := os.Stat(fileSub); err != nil {
		t.Errorf("fileSub %q should still exist", fileSub)
	}
}

func TestLocalStrmPath(t *testing.T) {
	task := config.TaskConfig{
		SourceDir: "/nas/movies",
		TargetDir: "/media/strm",
	}
	local, err := localStrmPath(task, "/nas/movies/action/hero.mp4")
	if err != nil {
		t.Fatalf("localStrmPath failed: %v", err)
	}
	expected := filepath.Join("/media/strm", "action", "hero.strm")
	if local != expected {
		t.Errorf("got %q, want %q", local, expected)
	}

	_, err = localStrmPath(task, "/nas/other/hero.mp4")
	if err == nil {
		t.Errorf("expected path traversal error, got nil")
	}
}

func TestInvalidRemoteName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"", true},
		{".", true},
		{"..", true},
		{"a/b", true},
		{`a\b`, true},
		{"..foo", false},
		{"movie.mp4", false},
	}
	for _, tc := range tests {
		if got := invalidRemoteName(tc.name); got != tc.want {
			t.Errorf("invalidRemoteName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSyncDeleteRefusesRootAndDot(t *testing.T) {
	log := slog.Default()
	for _, bad := range []string{"/", ".", ""} {
		if _, _, err := syncDelete(bad, map[string]bool{}, log); err == nil {
			t.Errorf("syncDelete(%q) should refuse dangerous target dir", bad)
		}
	}
}
