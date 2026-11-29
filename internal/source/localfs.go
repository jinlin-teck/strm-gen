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

	"strm-gen/internal/config"
)

// LocalFSSource 实现数据源 C：扫描本地挂载的 NFS/SMB 目录，支持挂载哨兵、防符号链接死循环与局域网 HTTP 链接生成。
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
	fi, err := os.Stat(s.task.SourceDir)
	if err != nil {
		return fmt.Errorf("访问源目录 %s 失败: %w", s.task.SourceDir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("源路径 %s 不是目录", s.task.SourceDir)
	}
	if s.task.SentinelFile != "" {
		if _, err := os.Stat(s.task.SentinelFile); err != nil {
			return fmt.Errorf("挂载哨兵文件不可用 (%s)，疑似 NFS/SMB 断联: %w", s.task.SentinelFile, err)
		}
		return nil
	}
	ents, err := os.ReadDir(s.task.SourceDir)
	if err != nil {
		return fmt.Errorf("读取源目录 %s 失败: %w", s.task.SourceDir, err)
	}
	if len(ents) == 0 {
		return fmt.Errorf("源目录 %s 为空且未配置哨兵文件，已中止以防挂载异常误删", s.task.SourceDir)
	}
	return nil
}

// Walk 使用 os.ReadDir 显式栈 DFS 遍历本地目录，跳过 NAS 系统/回收站目录并防符号链接循环。
func (s *LocalFSSource) Walk(ctx context.Context, onItem func(MediaItem) error) (int, error) {
	scanFailed := 0
	skipSymlinks := s.task.SkipSymlinksEnabled()
	type directory struct {
		path, realPath string
		parent         *directory
	}
	root := &directory{path: s.task.SourceDir}
	if !skipSymlinks {
		var err error
		root.realPath, err = filepath.EvalSymlinks(root.path)
		if err != nil {
			return 0, fmt.Errorf("解析源目录真实路径失败: %w", err)
		}
	}

	stack := []*directory{root}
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
			s.log.Warn("读取本地目录失败，跳过", "dir", dir.path, "err", err)
			scanFailed++
			continue
		}
		for _, ent := range ents {
			if err := ctx.Err(); err != nil {
				return scanFailed, err
			}
			name := ent.Name()
			if InvalidEntryName(name) || SkipLocalFSName(name) {
				continue
			}
			full := filepath.Join(dir.path, name)

			isSymlink := ent.Type()&os.ModeSymlink != 0
			if isSymlink && skipSymlinks {
				continue
			}

			var info os.FileInfo
			isDir := ent.IsDir()
			if isSymlink {
				statInfo, err := os.Stat(full)
				if err != nil {
					if ctxErr := ctx.Err(); ctxErr != nil {
						return scanFailed, ctxErr
					}
					if !errors.Is(err, os.ErrNotExist) {
						scanFailed++
					}
					s.log.Warn("读取符号链接失败，跳过", "path", full, "err", err)
					continue
				}
				info = statInfo
				isDir = statInfo.IsDir()
			}

			if isDir {
				child := &directory{path: full, parent: dir}
				if !skipSymlinks {
					realDir, err := filepath.EvalSymlinks(full)
					if err != nil {
						if ctxErr := ctx.Err(); ctxErr != nil {
							return scanFailed, ctxErr
						}
						scanFailed++
						s.log.Warn("解析目录真实路径失败，跳过", "path", full, "err", err)
						continue
					}
					ancestor := dir
					for ancestor != nil && ancestor.realPath != realDir {
						ancestor = ancestor.parent
					}
					if ancestor != nil {
						s.log.Warn("检测到循环符号链接目录，已跳过", "path", full, "target", realDir)
						continue
					}
					child.realPath = realDir
				}
				stack = append(stack, child)
				continue
			}

			if info == nil {
				var err error
				info, err = ent.Info()
				if err != nil {
					s.log.Warn("获取文件属性失败，跳过", "path", full, "err", err)
					scanFailed++
					continue
				}
			}
			if !info.Mode().IsRegular() {
				continue
			}

			rel, err := filepath.Rel(s.task.SourceDir, full)
			if err != nil || IsPathTraversal(rel) || rel == "." {
				s.log.Warn("跳过越界本地路径", "path", full, "err", err)
				continue
			}
			if err := onItem(MediaItem{
				RelPath: filepath.ToSlash(rel),
				FullID:  full,
				Name:    name,
				Size:    info.Size(),
			}); err != nil {
				return scanFailed, err
			}
		}
	}
	return scanFailed, nil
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
		return nil, -1, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, -1, err
	}
	return f, fi.Size(), nil
}
