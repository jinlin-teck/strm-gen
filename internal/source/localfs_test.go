package source

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"strm-gen/internal/config"
)

func TestLocalFSHealthCheckGuards(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 1) 空目录且无哨兵文件时拒绝扫描
	emptyDir := t.TempDir()
	srcEmpty := NewLocalFSSource(config.TaskConfig{
		SourceType: config.SourceLocalFS,
		SourceDir:  emptyDir,
		Mode:       config.ModeLocalPath,
	}, logger)
	if err := srcEmpty.HealthCheck(context.Background()); err == nil {
		t.Fatal("空源目录且无哨兵时 HealthCheck 应失败")
	}

	// 2) 配置哨兵但缺失时拒绝扫描
	nonEmpty := t.TempDir()
	_ = os.WriteFile(filepath.Join(nonEmpty, "movie.mkv"), []byte("v"), 0o644)
	sentinel := filepath.Join(nonEmpty, ".strm-mounted")
	srcSentinel := NewLocalFSSource(config.TaskConfig{
		SourceType:   config.SourceLocalFS,
		SourceDir:    nonEmpty,
		SentinelFile: sentinel,
		Mode:         config.ModeLocalPath,
	}, logger)
	if err := srcSentinel.HealthCheck(context.Background()); err == nil {
		t.Fatal("缺少哨兵文件时 HealthCheck 应失败")
	}
	_ = os.WriteFile(sentinel, nil, 0o644)
	if err := srcSentinel.HealthCheck(context.Background()); err != nil {
		t.Fatalf("哨兵存在时 HealthCheck 应通过: %v", err)
	}
}

func TestLocalFSWalkSkipsRecycleAndLoopSymlinks(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "#recycle"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "#recycle", "trash.mkv"), []byte("x"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "@eaDir"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "@eaDir", "thumb.mkv"), []byte("x"), 0o644)
	sub := filepath.Join(root, "电影 2024")
	_ = os.MkdirAll(sub, 0o755)
	_ = os.WriteFile(filepath.Join(sub, "A #1?.mkv"), []byte("video"), 0o644)
	_ = os.WriteFile(filepath.Join(sub, "A #1?.srt"), []byte("srt"), 0o644)

	// 构造循环软链
	loopLink := filepath.Join(sub, "loop")
	if err := os.Symlink(root, loopLink); err != nil {
		t.Skipf("当前环境不支持创建符号链接: %v", err)
	}

	// skip_symlinks=false 时也不得死循环，且依然跳过回收站
	noSkip := false
	yes := true
	src := NewLocalFSSource(config.TaskConfig{
		SourceType:   config.SourceLocalFS,
		SourceDir:    root,
		Mode:         config.ModeHTTPURL,
		HTTPPrefix:   "http://192.168.1.20:8090/movies/",
		URLEncode:    &yes,
		SkipSymlinks: &noSkip,
	}, logger)

	var items []MediaItem
	failed, err := src.Walk(context.Background(), func(it MediaItem) error {
		items = append(items, it)
		return nil
	})
	if err != nil || failed != 0 {
		t.Fatalf("Walk 失败: failed=%d err=%v", failed, err)
	}
	if len(items) != 2 {
		t.Fatalf("期望仅扫描到 2 个合法文件，实际 %+v", items)
	}

	strmStr, err := src.StrmContent(context.Background(), MediaItem{RelPath: "电影 2024/A #1?.mkv"})
	if err != nil {
		t.Fatal(err)
	}
	wantURL := "http://192.168.1.20:8090/movies/%E7%94%B5%E5%BD%B1%202024/A%20%231%3F.mkv"
	if strmStr != wantURL {
		t.Fatalf("http_url 输出 = %q, want %q", strmStr, wantURL)
	}

	// local_path 支持 prefix_to 重映射且不做编码
	srcLocal := NewLocalFSSource(config.TaskConfig{
		SourceType: config.SourceLocalFS,
		SourceDir:  root,
		Mode:       config.ModeLocalPath,
		PrefixTo:   "/container/movies",
	}, logger)
	localStr, err := srcLocal.StrmContent(context.Background(), MediaItem{
		RelPath: "电影 2024/A #1?.mkv",
		FullID:  filepath.Join(sub, "A #1?.mkv"),
	})
	if err != nil || localStr != "/container/movies/电影 2024/A #1?.mkv" {
		t.Fatalf("local_path 输出异常: %q err=%v", localStr, err)
	}
}

func TestLocalFSOpenCompanionBlocksSymlinkEscapeAndCountsWalkError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	outsideDir := t.TempDir()
	secret := filepath.Join(outsideDir, "secret.nfo")
	_ = os.WriteFile(secret, []byte("top-secret"), 0o644)

	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "ok.mkv"), []byte("v"), 0o644)
	escapeLink := filepath.Join(root, "escape.nfo")
	if err := os.Symlink(secret, escapeLink); err != nil {
		t.Skipf("当前环境不支持符号链接: %v", err)
	}

	noSkip := false
	src := NewLocalFSSource(config.TaskConfig{
		SourceType:   config.SourceLocalFS,
		SourceDir:    root,
		Mode:         config.ModeLocalPath,
		SkipSymlinks: &noSkip,
	}, logger)
	if _, _, err := src.OpenCompanion(context.Background(), MediaItem{
		RelPath: "escape.nfo",
		FullID:  escapeLink,
		Name:    "escape.nfo",
	}); err == nil {
		t.Fatal("OpenCompanion 不应跟随符号链接读取 source_dir 外部文件")
	}

	// 不可读子目录（chmod 0000）在 skip_symlinks=false 时应递增 scanFailed
	if os.Geteuid() != 0 {
		locked := filepath.Join(root, "locked")
		_ = os.MkdirAll(filepath.Join(locked, "sub"), 0o755)
		_ = os.Chmod(locked, 0o000)
		defer func() { _ = os.Chmod(locked, 0o755) }()

		failed, err := src.Walk(context.Background(), func(MediaItem) error { return nil })
		if err != nil {
			t.Fatalf("单个子目录不可读应计数跳过而非直接报错退出: %v", err)
		}
		if failed == 0 {
			t.Fatal("子目录不可读时 scanFailed 必须 > 0 以阻断 sync_delete")
		}
	}
}
