package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"strm-gen/internal/config"
)

// remoteStatConcurrency 是远程挂载（NFS/SMB/FUSE 等）扫描时并发 stat 的工作协程数。
// 每个文件 stat 都是一次网络 RTT，适度并发可显著缩短扫描耗时。
const remoteStatConcurrency = 16

// LocalFSSource 实现数据源 C：扫描本地/NFS/SMB 挂载目录，自动识别挂载类型，
// 支持挂载哨兵、防符号链接死循环、远程挂载并发 stat 与失效挂载中止。
type LocalFSSource struct {
	task config.TaskConfig
	log  *slog.Logger
}

// NewLocalFSSource 构造本地文件系统数据源。
func NewLocalFSSource(task config.TaskConfig, log *slog.Logger) *LocalFSSource {
	return &LocalFSSource{task: task, log: log}
}

// HealthCheck 在扫描前验证根目录存在可读、哨兵文件存在且（无哨兵时）根目录非空，
// 防止 NFS/SMB 断联后空目录触发 sync_delete 清空已有产物。
func (s *LocalFSSource) HealthCheck(_ context.Context) error {
	mount := DetectMountInfo(s.task.SourceDir)
	fi, err := os.Stat(s.task.SourceDir)
	if err != nil {
		if IsRemoteStaleError(mount.Remote, err) {
			return fmt.Errorf("网络挂载 %s 已失效: %w", s.task.SourceDir, err)
		}
		return fmt.Errorf("访问源目录 %s 失败: %w", s.task.SourceDir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("源路径 %s 不是目录", s.task.SourceDir)
	}
	if s.log != nil {
		s.log.Info("已识别源目录挂载类型", "dir", s.task.SourceDir, "mount", mount.String(), "remote", mount.Remote)
	}
	if s.task.SentinelFile != "" {
		if _, err := os.Stat(s.task.SentinelFile); err != nil {
			if IsRemoteStaleError(mount.Remote, err) {
				return fmt.Errorf("网络挂载 %s 已失效（哨兵 %s）: %w", s.task.SourceDir, s.task.SentinelFile, err)
			}
			return fmt.Errorf("挂载哨兵文件不可用 (%s)，疑似 NFS/SMB 断联: %w", s.task.SentinelFile, err)
		}
		return nil
	}
	ents, err := os.ReadDir(s.task.SourceDir)
	if err != nil {
		if IsRemoteStaleError(mount.Remote, err) {
			return fmt.Errorf("网络挂载 %s 已失效: %w", s.task.SourceDir, err)
		}
		return fmt.Errorf("读取源目录 %s 失败: %w", s.task.SourceDir, err)
	}
	if len(ents) == 0 {
		return fmt.Errorf("源目录 %s 为空且未配置哨兵文件，已中止以防挂载异常误删", s.task.SourceDir)
	}
	return nil
}

// remoteStaleError 表示远程挂载在扫描中途失效，需中止整个任务。
type remoteStaleError struct {
	path string
	err  error
}

func (e *remoteStaleError) Error() string {
	return fmt.Sprintf("网络挂载 %s 已失效: %v", e.path, e.err)
}

func (e *remoteStaleError) Unwrap() error { return e.err }

// localDirNode 是显式栈 DFS 中的目录节点，realPath 用于防符号链接循环。
type localDirNode struct {
	path, realPath string
	parent         *localDirNode
}

// entryOutcome 是单条目检查结果：err 非空表示处理出错，failed 标记是否计入扫描失败，
// stale 表示远程挂载失效需中止整个任务。
type entryOutcome struct {
	item     *MediaItem
	childDir *localDirNode
	warnMsg  string
	warnPath string
	err      error
	failed   bool
	stale    bool
}

// Walk 使用显式栈 DFS 遍历本地目录，跳过系统/回收站目录并防符号链接循环；
// 对远程挂载目录按目录并发 stat 条目以降低网络 RTT 开销，遇到远程挂载失效错误立即中止。
func (s *LocalFSSource) Walk(ctx context.Context, onItem func(MediaItem) error) (int, error) {
	scanFailed := 0
	skipSymlinks := s.task.SkipSymlinksEnabled()
	remote := DetectMountInfo(s.task.SourceDir).Remote

	root := &localDirNode{path: s.task.SourceDir}
	if !skipSymlinks {
		var err error
		root.realPath, err = filepath.EvalSymlinks(root.path)
		if err != nil {
			if IsRemoteStaleError(remote, err) {
				return 0, fmt.Errorf("网络挂载 %s 已失效: %w", s.task.SourceDir, err)
			}
			return 0, fmt.Errorf("解析源目录真实路径失败: %w", err)
		}
	}

	stack := []*localDirNode{root}
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return scanFailed, err
		}
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		ents, err := os.ReadDir(dir.path)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return scanFailed, ctxErr
			}
			if IsRemoteStaleError(remote, err) {
				return scanFailed + 1, &remoteStaleError{path: dir.path, err: err}
			}
			s.log.Warn("读取本地目录失败，跳过", "dir", dir.path, "err", err)
			scanFailed++
			continue
		}

		// 先按名称过滤无关条目（回收站、系统文件等），避免对它们发起无效 stat 网络请求。
		candidates := make([]os.DirEntry, 0, len(ents))
		for _, ent := range ents {
			name := ent.Name()
			if InvalidEntryName(name) || SkipLocalFSName(name) {
				continue
			}
			if skipSymlinks && ent.Type()&os.ModeSymlink != 0 {
				continue
			}
			candidates = append(candidates, ent)
		}

		outcomes, err := s.inspectEntries(ctx, dir, candidates, skipSymlinks, remote)
		if err != nil {
			var staleErr *remoteStaleError
			if errors.As(err, &staleErr) {
				return scanFailed + 1, err
			}
			return scanFailed, err
		}
		stack, scanFailed, err = s.applyOutcomes(ctx, dir.path, outcomes, stack, scanFailed, onItem)
		if err != nil {
			return scanFailed, err
		}
	}
	return scanFailed, nil
}

// inspectEntries 检查单目录内的候选条目；remote 为 true 且候选超过 1 个时并发 stat 以降低网络 RTT 开销。
// 任一协程发现远程挂载失效时立即停止派发后续条目，回收在途协程后返回 remoteStaleError。
func (s *LocalFSSource) inspectEntries(ctx context.Context, dir *localDirNode, candidates []os.DirEntry, skipSymlinks, remote bool) ([]entryOutcome, error) {
	outcomes := make([]entryOutcome, len(candidates))
	if remote && len(candidates) > 1 {
		scanCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		sem := make(chan struct{}, remoteStatConcurrency)
		var wg sync.WaitGroup
	dispatch:
		for i, ent := range candidates {
			if scanCtx.Err() != nil {
				break
			}
			wg.Add(1)
			select {
			case sem <- struct{}{}:
			case <-scanCtx.Done():
				wg.Done()
				break dispatch
			}
			if scanCtx.Err() != nil {
				<-sem
				wg.Done()
				break
			}
			go func(i int, ent os.DirEntry) {
				defer wg.Done()
				defer func() { <-sem }()
				out := s.inspectEntry(dir, ent, skipSymlinks, remote)
				outcomes[i] = out
				if out.stale {
					cancel(out.err)
				}
			}(i, ent)
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cause := context.Cause(scanCtx); cause != nil {
			return nil, &remoteStaleError{path: dir.path, err: cause}
		}
		return outcomes, nil
	}
	for i, ent := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out := s.inspectEntry(dir, ent, skipSymlinks, remote)
		outcomes[i] = out
		if out.stale {
			return nil, &remoteStaleError{path: dir.path, err: out.err}
		}
	}
	return outcomes, nil
}

// inspectEntry 检查单个目录条目并归类结果。
func (s *LocalFSSource) inspectEntry(dir *localDirNode, ent os.DirEntry, skipSymlinks, remote bool) entryOutcome {
	name := ent.Name()
	full := filepath.Join(dir.path, name)
	isSymlink := ent.Type()&os.ModeSymlink != 0

	var info os.FileInfo
	isDir := ent.IsDir()
	if isSymlink {
		statInfo, err := os.Stat(full)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return entryOutcome{warnMsg: "读取符号链接失败，跳过", warnPath: full, err: err}
			}
			if IsRemoteStaleError(remote, err) {
				return entryOutcome{warnMsg: "读取符号链接失败，疑似挂载失效", warnPath: full, err: err, stale: true}
			}
			return entryOutcome{warnMsg: "读取符号链接失败，跳过", warnPath: full, err: err, failed: true}
		}
		info = statInfo
		isDir = statInfo.IsDir()
	}

	if isDir {
		child := &localDirNode{path: full, parent: dir}
		if !skipSymlinks {
			realDir, err := filepath.EvalSymlinks(full)
			if err != nil {
				if IsRemoteStaleError(remote, err) {
					return entryOutcome{warnMsg: "解析目录真实路径失败，疑似挂载失效", warnPath: full, err: err, stale: true}
				}
				return entryOutcome{warnMsg: "解析目录真实路径失败，跳过", warnPath: full, err: err, failed: true}
			}
			ancestor := dir
			for ancestor != nil && ancestor.realPath != realDir {
				ancestor = ancestor.parent
			}
			if ancestor != nil {
				return entryOutcome{warnMsg: "检测到循环符号链接目录，已跳过", warnPath: full}
			}
			child.realPath = realDir
		}
		return entryOutcome{childDir: child}
	}

	if info == nil {
		var err error
		info, err = ent.Info()
		if err != nil {
			if IsRemoteStaleError(remote, err) {
				return entryOutcome{warnMsg: "获取文件属性失败，疑似挂载失效", warnPath: full, err: err, stale: true}
			}
			return entryOutcome{warnMsg: "获取文件属性失败，跳过", warnPath: full, err: err, failed: true}
		}
	}
	if !info.Mode().IsRegular() {
		return entryOutcome{}
	}

	rel, err := filepath.Rel(s.task.SourceDir, full)
	if err != nil || IsPathTraversal(rel) || rel == "." {
		return entryOutcome{warnMsg: "跳过越界本地路径", warnPath: full, err: err}
	}
	return entryOutcome{item: &MediaItem{
		RelPath: filepath.ToSlash(rel),
		FullID:  full,
		Name:    name,
		Size:    info.Size(),
	}}
}

// applyOutcomes 按条目顺序处理单目录结果：记录告警、统计失败、压栈子目录并回调 onItem；
// 远程挂载失效时立即返回错误以中止任务。
func (s *LocalFSSource) applyOutcomes(ctx context.Context, dirPath string, outcomes []entryOutcome, stack []*localDirNode, scanFailed int, onItem func(MediaItem) error) ([]*localDirNode, int, error) {
	for i := range outcomes {
		out := outcomes[i]
		if err := ctx.Err(); err != nil {
			return stack, scanFailed, err
		}
		if out.stale {
			return stack, scanFailed + 1, &remoteStaleError{path: dirPath, err: out.err}
		}
		if out.warnMsg != "" {
			if out.err != nil {
				s.log.Warn(out.warnMsg, "path", out.warnPath, "err", out.err)
			} else {
				s.log.Warn(out.warnMsg, "path", out.warnPath)
			}
			if out.failed {
				scanFailed++
			}
			continue
		}
		if out.childDir != nil {
			stack = append(stack, out.childDir)
			continue
		}
		if out.item != nil {
			if err := onItem(*out.item); err != nil {
				return stack, scanFailed, err
			}
		}
	}
	return stack, scanFailed, nil
}

// StrmContent 按 http_url 或 local_path 模式生成 .strm 内容。
func (s *LocalFSSource) StrmContent(_ context.Context, item MediaItem) (string, error) {
	switch s.task.Mode {
	case config.ModeHTTPURL:
		rel := strings.TrimLeft(item.RelPath, "/")
		if s.task.EncodeEnabled() {
			rel = EncodePathSegments(rel)
		}
		return strings.TrimRight(s.task.HTTPPrefix, "/") + "/" + rel, nil
	case config.ModeLocalPath:
		if s.task.PrefixTo != "" {
			return strings.TrimRight(filepath.ToSlash(s.task.PrefixTo), "/") + "/" + strings.TrimLeft(item.RelPath, "/"), nil
		}
		return filepath.ToSlash(item.FullID), nil
	}
	return "", fmt.Errorf("local_fs 不支持 mode %q", s.task.Mode)
}

// OpenCompanion 通过 os.OpenInRoot 打开本地伴生文件，阻断符号链接越出 source_dir。
func (s *LocalFSSource) OpenCompanion(_ context.Context, item MediaItem) (io.ReadCloser, int64, error) {
	rel := filepath.FromSlash(strings.TrimLeft(item.RelPath, "/"))
	if rel == "" || rel == "." || IsPathTraversal(rel) || filepath.IsAbs(rel) {
		return nil, -1, fmt.Errorf("非法伴生文件路径 %q", item.RelPath)
	}
	f, err := os.OpenInRoot(s.task.SourceDir, rel)
	if err != nil {
		if IsRemoteStaleError(DetectMountInfo(s.task.SourceDir).Remote, err) {
			return nil, -1, fmt.Errorf("网络挂载 %s 已失效: %w", s.task.SourceDir, err)
		}
		return nil, -1, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, -1, err
	}
	return f, fi.Size(), nil
}
