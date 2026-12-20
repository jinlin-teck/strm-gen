package source

import (
	"context"
	"errors"
	"fmt"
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
		Mode:       config.ModeRawPath,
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
		Mode:         config.ModeRawPath,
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
		PublicURL:    "http://192.168.1.20:8090/movies/",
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

	sample := MediaItem{
		RelPath: "电影 2024/A #1?.mkv",
		FullID:  filepath.Join(sub, "A #1?.mkv"),
	}
	strmStr, err := src.StrmContent(context.Background(), sample)
	if err != nil {
		t.Fatal(err)
	}
	wantURL := "http://192.168.1.20:8090/movies/%E7%94%B5%E5%BD%B1%202024/A%20%231%3F.mkv"
	if strmStr != wantURL {
		t.Fatalf("http_url 输出 = %q, want %q", strmStr, wantURL)
	}

	// raw_path 原样输出本地路径
	srcRaw := NewLocalFSSource(config.TaskConfig{
		SourceType: config.SourceLocalFS,
		SourceDir:  root,
		Mode:       config.ModeRawPath,
	}, logger)
	rawStr, err := srcRaw.StrmContent(context.Background(), sample)
	if err != nil || rawStr != filepath.ToSlash(sample.FullID) {
		t.Fatalf("raw_path 输出异常: %q err=%v", rawStr, err)
	}

	// path_replace 支持默认按 source_dir 替换为本地路径（默认不编码）或 HTTP 链接（默认编码）
	srcReplaceLocal := NewLocalFSSource(config.TaskConfig{
		SourceType: config.SourceLocalFS,
		SourceDir:  root,
		Mode:       config.ModePathReplace,
		PrefixTo:   "/container/movies",
	}, logger)
	localStr, err := srcReplaceLocal.StrmContent(context.Background(), sample)
	if err != nil || localStr != "/container/movies/电影 2024/A #1?.mkv" {
		t.Fatalf("path_replace 本地输出异常: %q err=%v", localStr, err)
	}

	srcReplaceHTTP := NewLocalFSSource(config.TaskConfig{
		SourceType: config.SourceLocalFS,
		SourceDir:  root,
		Mode:       config.ModePathReplace,
		PrefixTo:   "http://192.168.1.20:8090/movies",
	}, logger)
	httpStr, err := srcReplaceHTTP.StrmContent(context.Background(), sample)
	if err != nil || httpStr != wantURL {
		t.Fatalf("path_replace HTTP 输出异常: %q err=%v", httpStr, err)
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
		Mode:         config.ModeRawPath,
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

func describeOutcome(o entryOutcome) string {
	switch {
	case o.item != nil:
		return fmt.Sprintf("item:%s:%d", o.item.RelPath, o.item.Size)
	case o.childDir != nil:
		return "dir:" + o.childDir.path
	case o.warnMsg != "":
		return fmt.Sprintf("warn:%s:failed=%v:stale=%v", o.warnMsg, o.failed, o.stale)
	default:
		return "empty"
	}
}

func TestLocalFSInspectEntriesConcurrentMatchesSequential(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "a.mkv"), []byte("1"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "b.mkv"), []byte("22"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "sub"), 0o755)
	if err := os.Symlink(filepath.Join(root, "missing"), filepath.Join(root, "broken.link")); err != nil {
		t.Skipf("当前环境不支持创建符号链接: %v", err)
	}
	if err := os.Symlink(root, filepath.Join(root, "loop")); err != nil {
		t.Skipf("当前环境不支持创建符号链接: %v", err)
	}

	ents, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	dir := &localDirNode{path: root, realPath: realRoot}
	src := NewLocalFSSource(config.TaskConfig{
		SourceType: config.SourceLocalFS,
		SourceDir:  root,
		Mode:       config.ModeRawPath,
	}, logger)

	seq, err := src.inspectEntries(context.Background(), dir, ents, false, false)
	if err != nil {
		t.Fatal(err)
	}
	conc, err := src.inspectEntries(context.Background(), dir, ents, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(seq) != len(conc) {
		t.Fatalf("并发与串行结果数量不一致: %d vs %d", len(seq), len(conc))
	}

	var items, dirs, warns int
	for i := range seq {
		if got, want := describeOutcome(conc[i]), describeOutcome(seq[i]); got != want {
			t.Fatalf("条目 %d 并发结果 %q 与串行结果 %q 不一致", i, got, want)
		}
		switch {
		case conc[i].item != nil:
			items++
		case conc[i].childDir != nil:
			dirs++
		case conc[i].warnMsg != "":
			warns++
			if conc[i].failed || conc[i].stale {
				t.Fatalf("软链失败/循环告警不应计入失败或失效: %+v", conc[i])
			}
		}
	}
	if items != 2 || dirs != 1 || warns != 2 {
		t.Fatalf("期望 2 个文件、1 个子目录、2 个告警，实际 items=%d dirs=%d warns=%d", items, dirs, warns)
	}
}

func TestLocalFSApplyOutcomesCountsAndStaleAbort(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	src := NewLocalFSSource(config.TaskConfig{
		SourceType: config.SourceLocalFS,
		SourceDir:  t.TempDir(),
		Mode:       config.ModeRawPath,
	}, logger)
	ctx := context.Background()

	var items []MediaItem
	outcomes := []entryOutcome{
		{warnMsg: "读取符号链接失败，跳过", warnPath: "/x", err: os.ErrNotExist},
		{warnMsg: "获取文件属性失败，跳过", warnPath: "/y", err: errors.New("boom"), failed: true},
		{childDir: &localDirNode{path: "/sub"}},
		{item: &MediaItem{RelPath: "a.mkv", Name: "a.mkv", Size: 3}},
	}
	stack, failed, err := src.applyOutcomes(ctx, "/root", outcomes, nil, 0, func(it MediaItem) error {
		items = append(items, it)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if failed != 1 {
		t.Fatalf("期望仅 1 个失败条目，实际 %d", failed)
	}
	if len(stack) != 1 || stack[0].path != "/sub" {
		t.Fatalf("子目录未正确压栈: %+v", stack)
	}
	if len(items) != 1 || items[0].RelPath != "a.mkv" {
		t.Fatalf("文件回调异常: %+v", items)
	}

	// 远程挂载失效应立即返回错误并计入 1 个失败
	staleOutcomes := []entryOutcome{
		{item: &MediaItem{RelPath: "before.mkv"}},
		{warnMsg: "读取符号链接失败，疑似挂载失效", warnPath: "/z", err: errors.New("stale"), stale: true},
	}
	_, failed, err = src.applyOutcomes(ctx, "/root", staleOutcomes, nil, 2, func(MediaItem) error { return nil })
	if err == nil {
		t.Fatal("stale 结果应返回错误以中止任务")
	}
	if failed != 3 {
		t.Fatalf("stale 应使失败数 +1，期望 3 实际 %d", failed)
	}
}
