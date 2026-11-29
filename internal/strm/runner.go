// Package strm 实现基于统一 Source 接口的并发扫描、.strm 生成、伴生文件本地化与同步删除逻辑。
package strm

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"strm-gen/internal/config"
	"strm-gen/internal/source"
)

// Stats 是一次任务运行的统计结果。
type Stats struct {
	Scanned         int `json:"scanned"`          // 扫描到的视频文件数
	Created         int `json:"created"`          // 新生成/覆盖的 strm 数
	Skipped         int `json:"skipped"`          // 已存在且未覆盖而跳过的 strm 数
	Deleted         int `json:"deleted"`          // 同步删除的本地 strm 数
	Downloaded      int `json:"downloaded"`       // 下载/拷贝的伴生文件数
	Failed          int `json:"failed"`           // 处理失败的文件数
	BaselineSkipped int `json:"baseline_skipped"` // only_new 任务被基线过滤跳过的文件数
}

// Runner 执行 STRM 生成任务，面向 source.Source 接口编程。
type Runner struct{}

// New 创建 Runner。
func New() *Runner {
	return &Runner{}
}

// Run 执行一次全量任务，返回统计；only_new 任务还返回本次扫描到的完整基线条目（"FullID:Size"，已排序）。
// baseline 非 nil 时启用 only_new 基线过滤：基线内且本地文件不存在的条目直接跳过；
// 基线内但本地已有产物的条目照常处理（计入 generated，保护 sync_delete 不误删）。
func (r *Runner) Run(ctx context.Context, src source.Source, task config.TaskConfig, baseline []string, log *slog.Logger) (*Stats, []string, error) {
	if err := src.HealthCheck(ctx); err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(task.TargetDir, 0o755); err != nil {
		return nil, nil, fmt.Errorf("创建目标目录失败: %w", err)
	}

	stats := &Stats{}
	exts := map[string]bool{}
	for _, e := range task.Exts() {
		exts[e] = true
	}
	downloadExts := task.DownloadExts()

	var baselineSet map[string]bool
	if baseline != nil {
		baselineSet = make(map[string]bool, len(baseline))
		for _, e := range baseline {
			baselineSet[e] = true
		}
	}

	sem := make(chan struct{}, max(task.Concurrency, 1))
	dlSem := make(chan struct{}, max(task.Download.Concurrency, 1))
	var wg sync.WaitGroup
	var mu sync.Mutex
	generated := map[string]bool{}
	var scanFailed int
	var remoteVideos int
	entries := make([]string, 0)

	walkFailed, walkErr := src.Walk(ctx, func(item source.MediaItem) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		ext := strings.ToLower(path.Ext(item.Name))
		if !exts[ext] {
			if downloadExts[ext] {
				entry := ""
				if task.OnlyNew || baselineSet != nil {
					entry = fmt.Sprintf("%s:%d", item.FullID, item.Size)
				}
				if task.OnlyNew {
					entries = append(entries, entry)
				}
				if baselineSet != nil && baselineSet[entry] {
					if local, err := relLocalPath(task, item.RelPath); err != nil || !fileExists(local) {
						mu.Lock()
						stats.BaselineSkipped++
						mu.Unlock()
						return nil
					}
				}
				wg.Add(1)
				select {
				case dlSem <- struct{}{}:
				case <-ctx.Done():
					wg.Done()
					return ctx.Err()
				}
				go func(it source.MediaItem) {
					defer wg.Done()
					defer func() { <-dlSem }()
					downloaded, err := r.downloadOne(ctx, src, task, it, log)
					mu.Lock()
					defer mu.Unlock()
					switch {
					case err != nil:
						stats.Failed++
						log.Warn("下载伴生文件失败", "path", it.FullID, "err", err)
					case downloaded:
						stats.Downloaded++
					}
				}(item)
			}
			return nil
		}

		remoteVideos++
		entry := ""
		if task.OnlyNew || baselineSet != nil {
			entry = fmt.Sprintf("%s:%d", item.FullID, item.Size)
		}
		if task.OnlyNew {
			entries = append(entries, entry)
		}
		if baselineSet != nil && baselineSet[entry] {
			if local, err := localStrmPath(task, item.RelPath); err != nil || !fileExists(local) {
				mu.Lock()
				stats.BaselineSkipped++
				mu.Unlock()
				return nil
			}
		}

		mu.Lock()
		stats.Scanned++
		mu.Unlock()

		wg.Add(1)
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Done()
			return ctx.Err()
		}
		go func(it source.MediaItem) {
			defer wg.Done()
			defer func() { <-sem }()
			local, ok, err := r.processOne(ctx, src, task, it, log)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				stats.Failed++
				scanFailed++
				log.Warn("生成 strm 失败", "path", it.FullID, "err", err)
			case ok:
				stats.Created++
				generated[local] = true
			default:
				stats.Skipped++
				generated[local] = true
			}
		}(item)
		return nil
	})
	wg.Wait()

	if walkFailed > 0 {
		mu.Lock()
		stats.Failed += walkFailed
		scanFailed += walkFailed
		mu.Unlock()
	}
	if walkErr != nil {
		return stats, nil, walkErr
	}
	if err := ctx.Err(); err != nil {
		return stats, nil, err
	}

	// 存在任何扫描/生成失败或远端视频数低于保护阈值时跳过同步删除，防止异常数据误清空本地。
	if task.SyncDelete {
		var guardErr error
		if guard, ok := src.(interface{ CheckSyncDelete() error }); ok {
			guardErr = guard.CheckSyncDelete()
		}
		switch {
		case scanFailed > 0:
			log.Warn("本次运行存在失败项，已跳过同步删除以保护数据", "failed", scanFailed)
		case remoteVideos < task.MinVideosGuard():
			log.Warn("本次扫描视频数低于保护阈值，已跳过同步删除以保护数据",
				"videos", remoteVideos, "min", task.MinVideosGuard())
		case guardErr != nil:
			log.Warn("未能确认数据源完整性，已跳过同步删除", "err", guardErr)
		default:
			deleted, delFailed, err := syncDelete(task.TargetDir, generated, log)
			stats.Deleted = deleted
			stats.Failed += delFailed
			if err != nil {
				stats.Failed++
				log.Warn("同步删除失败", "err", err)
			}
		}
	}
	sort.Strings(entries)
	return stats, entries, nil
}

// processOne 处理单个视频文件。返回本地 strm 路径与是否新写入。
func (r *Runner) processOne(ctx context.Context, src source.Source, task config.TaskConfig, item source.MediaItem, log *slog.Logger) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	local, err := localStrmPath(task, item.RelPath)
	if err != nil {
		return "", false, err
	}

	if !task.Overwrite {
		if _, err := os.Stat(local); err == nil {
			return local, false, nil
		}
	}

	content, err := src.StrmContent(ctx, item)
	if err != nil {
		return local, false, err
	}

	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return local, false, err
	}
	if err := writeFileAtomic(local, []byte(content), 0o644); err != nil {
		return local, false, err
	}
	log.Debug("生成 strm", "local", local, "content", source.SanitizeURLForLog(content))
	return local, true, nil
}

// Snapshot 递归扫描任务源，返回全部受管文件（视频 + 伴生）的排序基线条目列表与视频总数。
func (r *Runner) Snapshot(ctx context.Context, src source.Source, task config.TaskConfig) ([]string, int, error) {
	if err := src.HealthCheck(ctx); err != nil {
		return nil, 0, err
	}
	videoExts := map[string]bool{}
	for _, e := range task.Exts() {
		videoExts[e] = true
	}
	exts := map[string]bool{}
	for e := range videoExts {
		exts[e] = true
	}
	for e := range task.DownloadExts() {
		exts[e] = true
	}

	videoCount := 0
	entries := make([]string, 0)
	scanFailed, err := src.Walk(ctx, func(item source.MediaItem) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		ext := strings.ToLower(path.Ext(item.Name))
		if exts[ext] {
			entries = append(entries, fmt.Sprintf("%s:%d", item.FullID, item.Size))
			if videoExts[ext] {
				videoCount++
			}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if scanFailed > 0 {
		return nil, 0, fmt.Errorf("快照扫描存在 %d 个失败目录，已中止建立基线", scanFailed)
	}
	sort.Strings(entries)
	return entries, videoCount, nil
}

// downloadOne 通过 Source.OpenCompanion 获取伴生文件流并原子落盘到目标目录对应位置。
func (r *Runner) downloadOne(ctx context.Context, src source.Source, task config.TaskConfig, item source.MediaItem, log *slog.Logger) (bool, error) {
	local, err := relLocalPath(task, item.RelPath)
	if err != nil {
		return false, err
	}

	if !task.Overwrite {
		if fi, err := os.Stat(local); err == nil {
			if (item.Size >= 0 && fi.Size() == item.Size) || (item.Size < 0 && fi.Size() > 0) {
				return false, nil
			}
		}
	}

	const maxCompanionSize = 512 << 20
	if item.Size > maxCompanionSize {
		return false, fmt.Errorf("伴生文件超过 512MB 大小上限 (%d 字节)", item.Size)
	}

	rc, expectedSize, err := src.OpenCompanion(ctx, item)
	if err != nil {
		return false, err
	}
	defer func() { _ = rc.Close() }()

	if expectedSize <= 0 && item.Size > 0 {
		expectedSize = item.Size
	}
	if expectedSize > maxCompanionSize {
		return false, fmt.Errorf("伴生文件超过 512MB 大小上限 (%d 字节)", expectedSize)
	}

	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return false, err
	}
	f, err := os.CreateTemp(filepath.Dir(local), filepath.Base(local)+".*.tmp")
	if err != nil {
		return false, err
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()

	n, err := io.Copy(f, io.LimitReader(rc, maxCompanionSize))
	if err == nil {
		switch {
		case expectedSize > 0 && n != expectedSize:
			err = fmt.Errorf("下载大小不符: 期望 %d 字节，实际 %d 字节", expectedSize, n)
		case expectedSize <= 0 && n == maxCompanionSize:
			err = fmt.Errorf("源未提供文件大小且下载达到 512MB 上限，文件可能被截断")
		}
	}
	if err == nil {
		err = f.Chmod(0o644)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, err
	}
	if err := os.Rename(tmp, local); err != nil {
		return false, err
	}
	renamed = true
	log.Debug("下载伴生文件", "local", local)
	return true, nil
}

// relLocalPath 计算条目在目标目录下的本地路径，先规范化再复核目标边界，防止嵌套 ".." 绕过。
func relLocalPath(task config.TaskConfig, relSlash string) (string, error) {
	rel := filepath.Clean(filepath.FromSlash(strings.TrimLeft(relSlash, "/")))
	if rel == "" || rel == "." || source.IsPathTraversal(rel) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("非法相对路径 %q", relSlash)
	}
	targetRoot := filepath.Clean(task.TargetDir)
	joined := filepath.Join(targetRoot, rel)
	checkRel, err := filepath.Rel(targetRoot, joined)
	if err != nil || checkRel == "." || source.IsPathTraversal(checkRel) {
		return "", fmt.Errorf("非法相对路径 %q", relSlash)
	}
	return joined, nil
}

// localStrmPath 计算视频条目对应的本地 .strm 路径。
func localStrmPath(task config.TaskConfig, relSlash string) (string, error) {
	local, err := relLocalPath(task, relSlash)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(local, filepath.Ext(local)) + ".strm", nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// writeFileAtomic 先写唯一临时文件再改名，避免并发竞态或进程中断留下截断文件。
func writeFileAtomic(target string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(target), filepath.Base(target)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return err
	}
	renamed = true
	return nil
}

// syncDelete 删除 targetDir 下不在 generated 集合中的 .strm 文件并清理空目录。
func syncDelete(targetDir string, generated map[string]bool, log *slog.Logger) (deleted int, failed int, err error) {
	clean := filepath.Clean(targetDir)
	if clean == "" || clean == "." || filepath.Dir(clean) == clean {
		return 0, 0, fmt.Errorf("拒绝在根目录或当前目录执行同步删除: %q", targetDir)
	}
	err = filepath.WalkDir(targetDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || strings.ToLower(filepath.Ext(p)) != ".strm" {
			return nil
		}
		if !generated[p] {
			if rmErr := os.Remove(p); rmErr != nil {
				failed++
				log.Warn("删除失败", "path", p, "err", rmErr)
				return nil
			}
			deleted++
			log.Info("删除多余 strm", "path", p)
		}
		return nil
	})
	if err != nil {
		return deleted, failed, err
	}
	cleanEmptyDirs(targetDir, log)
	return deleted, failed, nil
}

// cleanEmptyDirs 自底向上删除空目录（保留根目录）。
func cleanEmptyDirs(root string, log *slog.Logger) {
	root = filepath.Clean(root)
	if root == "" || root == "/" || root == "." {
		return
	}
	var dirs []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() && p != root {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Remove(dirs[i]); err == nil {
			log.Debug("清理空目录", "dir", dirs[i])
		}
	}
}
