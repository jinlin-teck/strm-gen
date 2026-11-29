package source

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strings"

	"strm-gen/internal/alist"
	"strm-gen/internal/config"
)

// OpenListSource 实现数据源 A（OpenList/Alist API），行为与原 openlist-strm 完全一致。
type OpenListSource struct {
	client   *alist.Client
	hc       *http.Client
	task     config.TaskConfig
	log      *slog.Logger
	basePath string
}

// NewOpenListSource 构造 OpenList 数据源实例。
func NewOpenListSource(client *alist.Client, hc *http.Client, task config.TaskConfig, log *slog.Logger) *OpenListSource {
	return &OpenListSource{
		client: client,
		hc:     hc,
		task:   task,
		log:    log,
	}
}

// HealthCheck 在需要拼接直链或下载伴生文件时校验 /api/me，并在 path_replace 时预检查 url_prefix。
func (s *OpenListSource) HealthCheck(ctx context.Context) error {
	if s.task.Mode == config.ModePathReplace {
		if err := CheckOpenListURLPrefix(s.client.BaseURL(), s.task.URLPrefix); err != nil {
			return err
		}
	}
	if s.task.Mode == config.ModeAlistURL || s.task.Mode == config.ModePathReplace || s.task.Download.Enable {
		bp, err := s.client.Me(ctx)
		if err != nil {
			return fmt.Errorf("获取用户信息失败: %w", err)
		}
		s.basePath = bp
	}
	return nil
}

// Walk 使用显式栈 DFS 遍历 OpenList 目录（refresh=true）。
func (s *OpenListSource) Walk(ctx context.Context, onItem func(MediaItem) error) (int, error) {
	scanFailed := 0
	stack := []string{s.task.SourceDir}
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return scanFailed, err
		}
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		items, err := s.client.List(ctx, dir, true)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return scanFailed, ctxErr
			}
			s.log.Warn("列目录失败，跳过", "dir", dir, "err", err)
			scanFailed++
			continue
		}
		for _, it := range items {
			if err := ctx.Err(); err != nil {
				return scanFailed, err
			}
			if InvalidEntryName(it.Name) {
				s.log.Warn("跳过非法远端文件名", "dir", dir, "name", it.Name)
				continue
			}
			if SkipBaseFile(it.Name) {
				continue
			}
			full := JoinSlash(dir, it.Name)
			if it.IsDir {
				stack = append(stack, full)
				continue
			}
			rel, err := relSlashPath(s.task.SourceDir, full)
			if err != nil {
				s.log.Warn("跳过越界远端路径", "path", full, "err", err)
				continue
			}
			if err := onItem(MediaItem{
				RelPath: rel,
				FullID:  full,
				Name:    it.Name,
				Size:    it.Size,
				Sign:    it.Sign,
			}); err != nil {
				return scanFailed, err
			}
		}
	}
	return scanFailed, nil
}

// StrmContent 按任务配置的模式生成 .strm 文本内容。
func (s *OpenListSource) StrmContent(_ context.Context, item MediaItem) (string, error) {
	switch s.task.Mode {
	case config.ModeAlistPath:
		return item.FullID, nil
	case config.ModeAlistURL:
		u := s.downloadURL(item, true, true)
		// 配置了 public_url 时，把直链域名替换为公网地址（签名与路径绑定，换域名仍有效）。
		if s.task.PublicURL != "" {
			u = strings.Replace(u, s.client.BaseURL(), s.task.PublicURL, 1)
		}
		return u, nil
	case config.ModePathReplace:
		raw := s.downloadURL(item, s.task.WithSign, s.task.EncodeEnabled())
		if !strings.HasPrefix(raw, s.task.URLPrefix) {
			return "", fmt.Errorf("URL %q 不包含前缀 %q", SanitizeURLForLog(raw), s.task.URLPrefix)
		}
		return s.task.PrefixTo + strings.TrimPrefix(raw, s.task.URLPrefix), nil
	}
	return "", fmt.Errorf("未知 mode %q", s.task.Mode)
}

// OpenCompanion 发起带签名的 HTTP GET 请求打开伴生文件读取流。
func (s *OpenListSource) OpenCompanion(ctx context.Context, item MediaItem) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.downloadURL(item, true, true), nil)
	if err != nil {
		return nil, -1, SanitizeURLError(err)
	}
	// 网盘（如 115）的下载签名与 UA 绑定，取链与跳转后的下载必须带一致的 UA。
	if ua := s.client.UserAgent(); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := s.hc.Do(req)
	if err != nil {
		return nil, -1, SanitizeURLError(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, -1, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	expectedSize := item.Size
	if expectedSize <= 0 && resp.ContentLength > 0 {
		expectedSize = resp.ContentLength
	}
	return resp.Body, expectedSize, nil
}

func (s *OpenListSource) downloadURL(item MediaItem, withSign, encode bool) string {
	abs := strings.TrimRight(s.basePath, "/") + EnsureSlash(item.FullID)
	if encode {
		abs = EncodePathSegments(abs)
	}
	u := s.client.BaseURL() + "/d" + abs
	if withSign && item.Sign != "" {
		u += "?sign=" + url.QueryEscape(item.Sign)
	}
	return u
}

func relSlashPath(sourceDir, fullPath string) (string, error) {
	rel, err := filepath.Rel(filepath.FromSlash(path.Clean(sourceDir)), filepath.FromSlash(fullPath))
	if err != nil || IsPathTraversal(rel) || rel == "." {
		return "", fmt.Errorf("非法相对路径 %q", fullPath)
	}
	return filepath.ToSlash(rel), nil
}
