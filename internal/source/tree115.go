package source

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"strm-gen/internal/alist"
	"strm-gen/internal/config"
)

// maxTreeFileSize 限定目录树文本最大大小（256MB），防止 glob 或远端误匹配超大文件写爆临时目录。
const maxTreeFileSize int64 = 256 << 20

const treeChecksumSuffix = ".sha256"
const maxChecksumFileSize = 8192

type treeSourceKind int

const (
	treeSourceLocal treeSourceKind = iota
	treeSourceHTTP
	treeSourceOpenList
)

type openListResolvedTree struct {
	downloadURL string
	size        int64
	checksumURL string
}

// TreeProbeResult 描述目录树探测诊断结果。
type TreeProbeResult struct {
	SourceKind  string
	MatchedFile string
	Size        int64
	ModTime     time.Time
	Entries     int
}

// Tree115Source 实现数据源 B：解析 115 导出的目录树文本文件（支持本地路径/glob、HTTP(S) 直链、openlist:// 路径），
// 并按通用输出模式（http_url / raw_path / path_replace）生成 .strm 内容。
type Tree115Source struct {
	alistClient *alist.Client
	hc          *http.Client
	task        config.TaskConfig

	treeKind          treeSourceKind
	resolvedFile      string
	resolvedInfo      os.FileInfo
	resolvedSize      int64
	resolvedModTime   time.Time
	resolvedOpenList  *openListResolvedTree
	usedFallbackTree  bool
	syncDeleteChecked bool
	syncDeleteErr     error
}

// NewTree115Source 构造 115 目录树数据源。
func NewTree115Source(alistClient *alist.Client, hc *http.Client, task config.TaskConfig) *Tree115Source {
	return &Tree115Source{
		alistClient: alistClient,
		hc:          withSafeRedirect(hc),
		task:        task,
	}
}

func (s *Tree115Source) userAgent() string {
	if s.alistClient != nil && strings.TrimSpace(s.alistClient.UserAgent()) != "" {
		return s.alistClient.UserAgent()
	}
	return config.DefaultUserAgent
}

func detectTreeSourceKind(treeFile string) treeSourceKind {
	switch {
	case config.IsOpenListTreeFile(treeFile):
		return treeSourceOpenList
	case config.IsHTTPTreeFile(treeFile):
		return treeSourceHTTP
	default:
		return treeSourceLocal
	}
}

// ResolveTreeFile 根据本地精确路径或 glob 模式查找最新且非空的目录树文件。
func ResolveTreeFile(pattern string) (string, os.FileInfo, error) {
	p, info, _, err := resolveTreeFile(pattern)
	return p, info, err
}

// resolveTreeFile 也报告无法确认是否选中了最新导出的情况。
func resolveTreeFile(pattern string) (string, os.FileInfo, bool, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return "", nil, false, fmt.Errorf("tree_file 不能为空")
	}
	if !strings.ContainsAny(pattern, "*?[") {
		fi, err := os.Stat(pattern)
		if err != nil {
			return "", nil, false, fmt.Errorf("读取目录树文件 %s 失败: %w", pattern, err)
		}
		if !fi.Mode().IsRegular() {
			return "", nil, false, fmt.Errorf("tree_file %q 必须为普通文件", pattern)
		}
		if fi.Size() == 0 {
			return "", nil, false, fmt.Errorf("目录树文件 %q 为空文件", pattern)
		}
		if fi.Size() > maxTreeFileSize {
			return "", nil, false, fmt.Errorf("目录树文件 %q 超过 %dMB 大小上限", pattern, maxTreeFileSize>>20)
		}
		return pattern, fi, false, nil
	}

	matches, err := filepath.Glob(pattern)
	if err != nil {
		return "", nil, false, fmt.Errorf("匹配目录树 glob %q 失败: %w", pattern, err)
	}
	type candidate struct {
		path string
		info os.FileInfo
	}
	var candidates []candidate
	var statFailed bool
	for _, m := range matches {
		if strings.HasSuffix(m, treeChecksumSuffix) {
			continue
		}
		fi, err := os.Stat(m)
		if err != nil {
			statFailed = true
			continue
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		candidates = append(candidates, candidate{path: m, info: fi})
	}
	sort.Slice(candidates, func(i, j int) bool {
		ti, tj := candidates[i].info.ModTime(), candidates[j].info.ModTime()
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return candidates[i].path > candidates[j].path
	})
	for i, c := range candidates {
		if size := c.info.Size(); size > 0 && size <= maxTreeFileSize {
			return c.path, c.info, statFailed || i > 0, nil
		}
	}
	return "", nil, false, fmt.Errorf("未找到匹配 %q 的非空目录树文件", pattern)
}

// HealthCheck 校验目录树来源可用（本地存在非空 / HTTP 可达未拒签 / OpenList 匹配到非空文件），
// 防止空文件、鉴权失败或未挂载触发 sync_delete。
func (s *Tree115Source) HealthCheck(ctx context.Context) error {
	raw := strings.TrimSpace(s.task.TreeFile)
	if raw == "" {
		return fmt.Errorf("tree_file 不能为空")
	}
	s.treeKind = detectTreeSourceKind(raw)
	s.resolvedFile = ""
	s.resolvedInfo = nil
	s.resolvedSize = 0
	s.resolvedModTime = time.Time{}
	s.resolvedOpenList = nil
	s.usedFallbackTree = false

	switch s.treeKind {
	case treeSourceLocal:
		p, fi, fallback, err := resolveTreeFile(raw)
		if err != nil {
			return err
		}
		s.resolvedFile = p
		s.resolvedInfo = fi
		s.resolvedSize = fi.Size()
		s.resolvedModTime = fi.ModTime()
		s.usedFallbackTree = fallback
		return nil

	case treeSourceHTTP:
		return s.healthCheckHTTP(ctx, raw)

	case treeSourceOpenList:
		return s.healthCheckOpenList(ctx, raw)
	}
	return fmt.Errorf("不支持的目录树来源")
}

func (s *Tree115Source) healthCheckHTTP(ctx context.Context, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("目录树地址 %q 不是有效的 http(s) URL", SanitizeURLForLog(rawURL))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return SanitizeURLError(err)
	}
	req.Header.Set("User-Agent", s.userAgent())
	ApplyHTTPAuth(req, s.task.HTTPAuth)

	resp, err := s.hc.Do(req)
	if err != nil {
		return fmt.Errorf("探测 HTTP 目录树失败: %w", SanitizeURLError(err))
	}
	_ = resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented:
		// 部分静态服务或网盘直链不支持 HEAD，留待 Walk 阶段 GET 时校验。
	case resp.StatusCode == http.StatusForbidden && resp.Request != nil && !SameOriginURL(rawURL, resp.Request.URL.String()):
		// 跨源重定向后的 403 常见于仅对 GET 签名的对象存储/网盘预签名链接，留待 Walk 阶段 GET 时校验。
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("访问 HTTP 目录树被拒绝 (HTTP %d)；请检查鉴权配置，若为 OpenList 直链请确认是否开启了下载签名（或改用 openlist:// 路径）", resp.StatusCode)
	case resp.StatusCode >= 400:
		return fmt.Errorf("HTTP 目录树不可用 (HTTP %d)", resp.StatusCode)
	default:
		if ct := strings.ToLower(resp.Header.Get("Content-Type")); strings.Contains(ct, "application/json") {
			return fmt.Errorf("HTTP 目录树返回了 JSON 响应而非文本，若为 OpenList 直链请检查下载签名或访问权限（或改用 openlist:// 路径）")
		}
		if resp.ContentLength == 0 {
			return fmt.Errorf("HTTP 目录树文件内容为空")
		}
		if resp.ContentLength > maxTreeFileSize {
			return fmt.Errorf("HTTP 目录树文件超过 %dMB 大小上限", maxTreeFileSize>>20)
		}
		if resp.ContentLength > 0 {
			s.resolvedSize = resp.ContentLength
		}
		if lm := resp.Header.Get("Last-Modified"); lm != "" {
			if t, err := http.ParseTime(lm); err == nil {
				s.resolvedModTime = t
			}
		}
	}
	s.resolvedFile = SanitizeURLForLog(rawURL)
	return nil
}

func (s *Tree115Source) healthCheckOpenList(ctx context.Context, raw string) error {
	if s.alistClient == nil {
		return fmt.Errorf("使用 openlist:// 目录树需要先配置全局 OpenList 连接（base_url 与 token）")
	}
	olPath, err := config.ParseOpenListTreePath(raw)
	if err != nil {
		return fmt.Errorf("tree_file 非法: %w", err)
	}
	basePath, err := s.alistClient.Me(ctx)
	if err != nil {
		return fmt.Errorf("获取 OpenList 用户信息失败: %w", err)
	}
	dir := path.Dir(olPath)
	pattern := path.Base(olPath)
	isGlob := strings.ContainsAny(pattern, "*?[")

	items, err := s.alistClient.List(ctx, dir, true)
	if err != nil {
		return fmt.Errorf("列出 OpenList 目录树目录 %s 失败: %w", dir, err)
	}

	type candidate struct {
		item    alist.FsItem
		modTime time.Time
	}
	byName := make(map[string]alist.FsItem, len(items))
	var candidates []candidate
	for _, it := range items {
		if it.IsDir || InvalidEntryName(it.Name) {
			continue
		}
		byName[it.Name] = it
		if isGlob {
			if strings.HasSuffix(it.Name, treeChecksumSuffix) {
				continue
			}
			matched, matchErr := path.Match(pattern, it.Name)
			if matchErr != nil {
				return fmt.Errorf("匹配 OpenList 目录树通配符 %q 失败: %w", pattern, matchErr)
			}
			if !matched {
				continue
			}
		} else if it.Name != pattern {
			continue
		}
		candidates = append(candidates, candidate{
			item:    it,
			modTime: parseOpenListModified(it.Modified),
		})
	}
	if len(candidates) == 0 {
		return fmt.Errorf("OpenList 目录 %s 中未找到匹配 %q 的目录树文件", dir, pattern)
	}

	sort.Slice(candidates, func(i, j int) bool {
		ti, tj := candidates[i].modTime, candidates[j].modTime
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return candidates[i].item.Name > candidates[j].item.Name
	})

	for i, c := range candidates {
		if c.item.Size > 0 && c.item.Size <= maxTreeFileSize {
			full := JoinSlash(dir, c.item.Name)
			dlURL := buildOpenListDownloadURL(s.alistClient.BaseURL(), basePath, full, c.item.Sign)
			resolved := &openListResolvedTree{
				downloadURL: dlURL,
				size:        c.item.Size,
			}
			checksumName := c.item.Name + treeChecksumSuffix
			if csItem, ok := byName[checksumName]; ok && !csItem.IsDir && csItem.Size > 0 && csItem.Size <= maxChecksumFileSize {
				resolved.checksumURL = buildOpenListDownloadURL(s.alistClient.BaseURL(), basePath, JoinSlash(dir, checksumName), csItem.Sign)
			}
			s.resolvedOpenList = resolved
			s.resolvedFile = "openlist://" + full
			s.resolvedSize = c.item.Size
			s.resolvedModTime = c.modTime
			s.usedFallbackTree = i > 0
			return nil
		}
	}
	return fmt.Errorf("OpenList 目录 %s 中匹配的目录树文件均为空或超过 %dMB 上限", dir, maxTreeFileSize>>20)
}

func parseOpenListModified(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t
	}
	return time.Time{}
}

func buildOpenListDownloadURL(baseURL, basePath, fullPath, sign string) string {
	abs := strings.TrimRight(basePath, "/") + EnsureSlash(fullPath)
	u := strings.TrimRight(baseURL, "/") + "/d" + EncodePathSegments(abs)
	if sign != "" {
		u += "?sign=" + url.QueryEscape(sign)
	}
	return u
}

// Walk 将目录树先顺序拷贝/下载到本地临时文件再流式解码解析，避免长时间占用 FUSE 或网络句柄。
func (s *Tree115Source) Walk(ctx context.Context, onItem func(MediaItem) error) (int, error) {
	s.syncDeleteChecked = false
	s.syncDeleteErr = nil
	if s.resolvedFile == "" {
		if err := s.HealthCheck(ctx); err != nil {
			return 0, err
		}
	}

	var checksumWriter io.Writer
	checksum := sha256.New()
	if s.task.SyncDelete && !s.usedFallbackTree {
		checksumWriter = checksum
	}

	var (
		tmpPath string
		err     error
	)
	switch s.treeKind {
	case treeSourceLocal:
		tmpPath, err = copyTreeToTemp(ctx, s.resolvedFile, s.resolvedInfo, checksumWriter)
		if err != nil {
			return 0, err
		}
	case treeSourceHTTP:
		var written int64
		tmpPath, written, err = downloadHTTPToTemp(ctx, s.hc, s.task.TreeFile, s.task.HTTPAuth, s.userAgent(), -1, checksumWriter)
		if err != nil {
			return 0, err
		}
		s.resolvedSize = written
	case treeSourceOpenList:
		if s.resolvedOpenList == nil {
			return 0, fmt.Errorf("未解析到 OpenList 目录树文件")
		}
		var written int64
		tmpPath, written, err = downloadHTTPToTemp(ctx, s.hc, s.resolvedOpenList.downloadURL, nil, s.userAgent(), s.resolvedOpenList.size, checksumWriter)
		if err != nil {
			return 0, err
		}
		s.resolvedSize = written
	default:
		return 0, fmt.Errorf("不支持的目录树来源")
	}
	defer func() { _ = os.Remove(tmpPath) }()

	if s.task.SyncDelete {
		digest := hex.EncodeToString(checksum.Sum(nil))
		switch {
		case s.usedFallbackTree:
			s.syncDeleteErr = fmt.Errorf("无法确认通配符已选中最新的目录树文件")
		case s.treeKind == treeSourceLocal:
			s.syncDeleteErr = verifyTreeChecksum(s.resolvedFile+treeChecksumSuffix, digest)
		case s.treeKind == treeSourceHTTP:
			csURL, csErr := buildHTTPChecksumURL(s.task.TreeFile)
			if csErr != nil {
				s.syncDeleteErr = csErr
			} else {
				s.syncDeleteErr = verifyHTTPTreeChecksum(ctx, s.hc, csURL, s.task.HTTPAuth, s.userAgent(), digest)
			}
		case s.treeKind == treeSourceOpenList:
			if s.resolvedOpenList == nil || s.resolvedOpenList.checksumURL == "" {
				s.syncDeleteErr = fmt.Errorf("OpenList 同目录未找到同名 .sha256 校验文件")
			} else {
				s.syncDeleteErr = verifyHTTPTreeChecksum(ctx, s.hc, s.resolvedOpenList.checksumURL, nil, s.userAgent(), digest)
			}
		}
		s.syncDeleteChecked = true
	}

	f, err := os.Open(tmpPath)
	if err != nil {
		return 0, fmt.Errorf("打开目录树临时文件失败: %w", err)
	}
	defer func() { _ = f.Close() }()

	decoded, err := newTreeTextReader(f)
	if err != nil {
		return 0, err
	}
	if err := walkTreeStream(ctx, decoded, s.task.SourceDir, onItem); err != nil {
		return 0, err
	}
	return 0, nil
}

// CheckSyncDelete 返回本次扫描的目录树是否有匹配的完整导出校验文件。
func (s *Tree115Source) CheckSyncDelete() error {
	if !s.syncDeleteChecked {
		return fmt.Errorf("未校验目录树完整性")
	}
	return s.syncDeleteErr
}

// ProbeTreeFile 使用正式扫描流程检查目录树来源及源前缀（支持本地路径/glob、HTTP(S) 与 openlist://）。
func ProbeTreeFile(ctx context.Context, alistClient *alist.Client, hc *http.Client, task config.TaskConfig) (*TreeProbeResult, error) {
	s := NewTree115Source(alistClient, hc, task)
	count := 0
	_, err := s.Walk(ctx, func(MediaItem) error {
		count++
		return nil
	})
	if err != nil {
		return nil, err
	}
	kind := "local"
	switch s.treeKind {
	case treeSourceHTTP:
		kind = "http"
	case treeSourceOpenList:
		kind = "openlist"
	}
	return &TreeProbeResult{
		SourceKind:  kind,
		MatchedFile: s.resolvedFile,
		Size:        s.resolvedSize,
		ModTime:     s.resolvedModTime,
		Entries:     count,
	}, nil
}

func buildHTTPChecksumURL(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("无法构造 HTTP 目录树校验文件地址")
	}
	if u.RawQuery != "" {
		return "", fmt.Errorf("带查询签名参数的 HTTP 目录树无法自动推断 .sha256 校验文件（如为 OpenList 建议改用 openlist:// 路径）")
	}
	u.Path += treeChecksumSuffix
	if u.RawPath != "" {
		u.RawPath += treeChecksumSuffix
	}
	return u.String(), nil
}

func verifyHTTPTreeChecksum(ctx context.Context, hc *http.Client, csURL string, auth *config.HTTPAuthConfig, ua, digest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, csURL, nil)
	if err != nil {
		return SanitizeURLError(err)
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	ApplyHTTPAuth(req, auth)

	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("下载目录树校验文件 %s 失败: %w", SanitizeURLForLog(csURL), SanitizeURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("无法读取目录树校验文件 %s (HTTP %d)", SanitizeURLForLog(csURL), resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxChecksumFileSize+1))
	if err != nil {
		return fmt.Errorf("读取目录树校验文件 %s 失败: %w", SanitizeURLForLog(csURL), SanitizeURLError(err))
	}
	fields := strings.Fields(string(data))
	if len(data) > maxChecksumFileSize || len(fields) == 0 || !strings.EqualFold(fields[0], digest) {
		return fmt.Errorf("目录树校验文件 %s 与本次扫描内容不匹配", SanitizeURLForLog(csURL))
	}
	return nil
}

func verifyTreeChecksum(p, digest string) error {
	info, err := os.Stat(p)
	if err != nil {
		return fmt.Errorf("无法读取目录树校验文件 %s: %w", p, err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxChecksumFileSize {
		return fmt.Errorf("目录树校验文件 %s 格式不正确", p)
	}
	file, err := os.Open(p)
	if err != nil {
		return fmt.Errorf("无法读取目录树校验文件 %s: %w", p, err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxChecksumFileSize+1))
	if err != nil {
		return fmt.Errorf("读取目录树校验文件 %s 失败: %w", p, err)
	}
	fields := strings.Fields(string(data))
	if len(data) > maxChecksumFileSize || len(fields) == 0 || !strings.EqualFold(fields[0], digest) {
		return fmt.Errorf("目录树校验文件 %s 与本次扫描内容不匹配", p)
	}
	return nil
}

type openListErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func detectOpenListJSONError(contentType string, head []byte) (string, bool) {
	trimmed := bytes.TrimSpace(head)
	isJSONCT := strings.Contains(strings.ToLower(contentType), "application/json")
	if !isJSONCT && (len(trimmed) == 0 || trimmed[0] != '{') {
		return "", false
	}
	var env openListErrorBody
	if err := json.Unmarshal(trimmed, &env); err == nil && (env.Code != 0 || env.Message != "") {
		if env.Message != "" {
			return fmt.Sprintf("code %d: %s", env.Code, env.Message), true
		}
		return fmt.Sprintf("code %d", env.Code), true
	}
	if isJSONCT {
		return "服务端返回了 JSON 响应而非目录树文本", true
	}
	return "", false
}

func downloadHTTPToTemp(ctx context.Context, hc *http.Client, rawURL string, auth *config.HTTPAuthConfig, ua string, expectedSize int64, checksum io.Writer) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", 0, SanitizeURLError(err)
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	ApplyHTTPAuth(req, auth)

	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("下载目录树 %s 失败: %w", SanitizeURLForLog(rawURL), SanitizeURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", 0, fmt.Errorf("下载目录树被拒绝 (HTTP %d)；请检查鉴权配置，若为 OpenList 直链请确认是否开启了下载签名（或改用 openlist:// 路径）", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("下载目录树 %s 失败: HTTP %d", SanitizeURLForLog(rawURL), resp.StatusCode)
	}

	if expectedSize <= 0 && resp.ContentLength > 0 {
		expectedSize = resp.ContentLength
	}
	if expectedSize > maxTreeFileSize {
		return "", 0, fmt.Errorf("目录树 %s 超过 %dMB 大小上限", SanitizeURLForLog(rawURL), maxTreeFileSize>>20)
	}

	tmp, err := os.CreateTemp("", "strm-gen-tree115-*.txt")
	if err != nil {
		return "", 0, fmt.Errorf("创建临时目录树文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	buf := make([]byte, 64*1024)
	var dst io.Writer = tmp
	if checksum != nil {
		dst = io.MultiWriter(tmp, checksum)
	}
	var written int64
	var headBuf []byte
	limited := io.LimitReader(resp.Body, maxTreeFileSize+1)
	for {
		if err := ctx.Err(); err != nil {
			_ = tmp.Close()
			return "", 0, err
		}
		nr, rErr := limited.Read(buf)
		if nr > 0 {
			if len(headBuf) < 1024 {
				take := min(nr, 1024-len(headBuf))
				headBuf = append(headBuf, buf[:take]...)
			}
			nw, wErr := dst.Write(buf[:nr])
			written += int64(nw)
			if wErr != nil {
				_ = tmp.Close()
				return "", 0, fmt.Errorf("写入临时目录树文件失败: %w", wErr)
			}
			if written > maxTreeFileSize {
				_ = tmp.Close()
				return "", 0, fmt.Errorf("目录树 %s 超过 %dMB 大小上限", SanitizeURLForLog(rawURL), maxTreeFileSize>>20)
			}
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			_ = tmp.Close()
			return "", 0, fmt.Errorf("读取目录树 %s 失败: %w", SanitizeURLForLog(rawURL), SanitizeURLError(rErr))
		}
	}
	if err := tmp.Close(); err != nil {
		return "", 0, fmt.Errorf("关闭临时目录树文件失败: %w", err)
	}
	if written == 0 {
		return "", 0, fmt.Errorf("目录树 %s 内容为空", SanitizeURLForLog(rawURL))
	}
	if msg, isErrJSON := detectOpenListJSONError(resp.Header.Get("Content-Type"), headBuf); isErrJSON {
		return "", 0, fmt.Errorf("目录树地址返回 JSON 错误 (%s)；若为 OpenList 直链请检查是否开启了下载签名（或改用 openlist:// 路径）", msg)
	}
	if expectedSize > 0 && written != expectedSize {
		return "", 0, fmt.Errorf("目录树 %s 下载不完整: 期望 %d 字节，实际 %d 字节", SanitizeURLForLog(rawURL), expectedSize, written)
	}
	keep = true
	return tmpPath, written, nil
}

func copyTreeToTemp(ctx context.Context, srcPath string, info os.FileInfo, checksum io.Writer) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return "", fmt.Errorf("打开目录树文件 %s 失败: %w", srcPath, err)
	}
	defer func() { _ = src.Close() }()

	tmp, err := os.CreateTemp("", "strm-gen-tree115-*.txt")
	if err != nil {
		return "", fmt.Errorf("创建临时目录树文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()

	buf := make([]byte, 64*1024)
	var dst io.Writer = tmp
	if checksum != nil {
		dst = io.MultiWriter(tmp, checksum)
	}
	var written int64
	limited := io.LimitReader(src, maxTreeFileSize+1)
	for {
		if err := ctx.Err(); err != nil {
			_ = tmp.Close()
			return "", err
		}
		nr, rErr := limited.Read(buf)
		if nr > 0 {
			nw, wErr := dst.Write(buf[:nr])
			written += int64(nw)
			if wErr != nil {
				_ = tmp.Close()
				return "", fmt.Errorf("写入临时目录树文件失败: %w", wErr)
			}
			if written > maxTreeFileSize {
				_ = tmp.Close()
				return "", fmt.Errorf("目录树文件 %s 超过 %dMB 大小上限", srcPath, maxTreeFileSize>>20)
			}
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			_ = tmp.Close()
			return "", fmt.Errorf("读取目录树文件 %s 失败: %w", srcPath, rErr)
		}
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("关闭临时目录树文件失败: %w", err)
	}
	if written == 0 {
		return "", fmt.Errorf("目录树文件 %s 内容为空", srcPath)
	}
	if info != nil && info.Size() > 0 && written != info.Size() {
		return "", fmt.Errorf("目录树文件 %s 读取不完整: 期望 %d 字节，实际 %d 字节", srcPath, info.Size(), written)
	}
	keep = true
	return tmpPath, nil
}

// StrmContent 按统一输出模式（http_url / raw_path / path_replace）生成 .strm 内容。
func (s *Tree115Source) StrmContent(_ context.Context, item MediaItem) (string, error) {
	return FormatGenericStrmContent(s.task, item, false)
}

// OpenCompanion 根据任务输出映射目标读取伴生文件：
// 目标为 http(s):// 时发起 HTTP GET（受任务伴生并发限制，带可选 http_auth）；目标为本地绝对路径时用 os.OpenInRoot 安全读取。
func (s *Tree115Source) OpenCompanion(ctx context.Context, item MediaItem) (io.ReadCloser, int64, error) {
	target, err := FormatGenericStrmContent(s.task, item, true)
	if err != nil {
		return nil, -1, err
	}

	if config.IsHTTPPrefix(target) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, -1, SanitizeURLError(err)
		}
		if ua := s.userAgent(); ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		ApplyHTTPAuth(req, s.task.HTTPAuth)

		resp, err := s.hc.Do(req)
		if err != nil {
			return nil, -1, SanitizeURLError(err)
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			_ = resp.Body.Close()
			return nil, -1, fmt.Errorf("伴生文件 HTTP %d（访问被拒绝，请检查鉴权或 OpenList 签名配置）", resp.StatusCode)
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return nil, -1, fmt.Errorf("伴生文件 HTTP %d", resp.StatusCode)
		}
		ext := strings.ToLower(path.Ext(item.Name))
		if ext != ".json" && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
			_ = resp.Body.Close()
			return nil, -1, fmt.Errorf("伴生文件返回了 JSON 错误响应，请检查 OpenList 签名或 HTTP 访问权限")
		}
		expected := int64(-1)
		if resp.ContentLength > 0 {
			expected = resp.ContentLength
		}
		return resp.Body, expected, nil
	}

	localTarget := filepath.FromSlash(target)
	if !filepath.IsAbs(localTarget) {
		return nil, -1, fmt.Errorf("当前输出映射结果 %q 既非 HTTP 链接也非本地绝对路径，无法读取伴生文件", target)
	}
	root, err := s.companionLocalRoot()
	if err != nil {
		return nil, -1, err
	}
	rel, err := filepath.Rel(root, filepath.Clean(localTarget))
	if err != nil || rel == "" || rel == "." || IsPathTraversal(rel) || filepath.IsAbs(rel) {
		return nil, -1, fmt.Errorf("非法伴生文件路径 %q", item.RelPath)
	}
	f, err := os.OpenInRoot(root, rel)
	if err != nil {
		return nil, -1, err
	}
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		_ = f.Close()
		return nil, -1, fmt.Errorf("伴生文件本地读取异常 %s", item.RelPath)
	}
	return f, fi.Size(), nil
}

// companionLocalRoot 计算本地伴生文件的 os.OpenInRoot 安全约束根目录：
// 按任务输出映射规则将 source_dir 映射至本地目录，并拒绝退化为系统根目录（如 "/"）。
func (s *Tree115Source) companionLocalRoot() (string, error) {
	sourceDir := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(s.task.SourceDir), "/"))
	var mapped string
	switch s.task.Mode {
	case config.ModeRawPath:
		mapped = sourceDir
	case config.ModePathReplace:
		srcPrefix := strings.TrimSpace(s.task.URLPrefix)
		if srcPrefix == "" {
			srcPrefix = sourceDir
		} else {
			srcPrefix = path.Clean(filepath.ToSlash(srcPrefix))
		}
		trimSrc := strings.TrimRight(srcPrefix, "/")
		var rest string
		switch {
		case trimSrc == "":
			if sourceDir != "/" {
				rest = sourceDir
			}
		case sourceDir == trimSrc:
			rest = ""
		case strings.HasPrefix(sourceDir, trimSrc+"/"):
			rest = strings.TrimPrefix(sourceDir, trimSrc)
		default:
			return "", fmt.Errorf("伴生文件本地映射根目录无效：source_dir %q 不包含前缀 %q", sourceDir, srcPrefix)
		}
		if s.task.PathReplaceEncodeEnabled() && rest != "" {
			rest = EncodePathSegments(rest)
		}
		prefixTo := strings.TrimSpace(s.task.PrefixTo)
		if prefixTo == "" {
			if rest == "" {
				mapped = "/"
			} else {
				mapped = rest
			}
		} else {
			mapped = strings.TrimRight(filepath.ToSlash(prefixTo), "/") + rest
			if mapped == "" {
				mapped = "/"
			}
		}
	default:
		return "", fmt.Errorf("当前模式 %q 不支持本地伴生文件读取", s.task.Mode)
	}

	cand := filepath.Clean(filepath.FromSlash(mapped))
	if !filepath.IsAbs(cand) {
		return "", fmt.Errorf("伴生文件本地映射根目录 %q 不是绝对路径", cand)
	}
	if filepath.Dir(cand) == cand {
		return "", fmt.Errorf("拒绝以系统根目录 %q 作为伴生文件读取根，请配置具体子目录", cand)
	}
	return cand, nil
}

// --- 零依赖流式 BOM 检测与 UTF-16/UTF-8 解码 ---

type textEncoding int

const (
	encUTF8 textEncoding = iota
	encUTF16LE
	encUTF16BE
)

func newTreeTextReader(r io.Reader) (io.Reader, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	head, err := br.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return nil, fmt.Errorf("探测目录树编码失败: %w", err)
	}
	enc := encUTF8
	skip := 0
	switch {
	case len(head) >= 2 && head[0] == 0xFF && head[1] == 0xFE:
		enc = encUTF16LE
		skip = 2
	case len(head) >= 2 && head[0] == 0xFE && head[1] == 0xFF:
		enc = encUTF16BE
		skip = 2
	case len(head) >= 3 && head[0] == 0xEF && head[1] == 0xBB && head[2] == 0xBF:
		enc = encUTF8
		skip = 3
	case len(head) >= 2 && head[0] != 0 && head[1] == 0:
		// 无 BOM 的 UTF-16LE 启发式探测（ASCII 首字符低位非零、高位为零）
		enc = encUTF16LE
	case len(head) >= 2 && head[0] == 0 && head[1] != 0:
		enc = encUTF16BE
	}
	if skip > 0 {
		if _, err := br.Discard(skip); err != nil {
			return nil, err
		}
	}
	if enc == encUTF8 {
		return br, nil
	}
	return &utf16StreamReader{
		src:       br,
		bigEndian: enc == encUTF16BE,
		rawBuf:    make([]byte, 0, 16*1024),
		readBuf:   make([]byte, 16*1024),
	}, nil
}

type utf16StreamReader struct {
	src       io.Reader
	bigEndian bool
	rawBuf    []byte
	utf8Buf   []byte
	utf8Off   int
	u16Buf    []uint16
	readBuf   []byte
	eof       bool
}

func (r *utf16StreamReader) Read(p []byte) (int, error) {
	if r.utf8Off < len(r.utf8Buf) {
		n := copy(p, r.utf8Buf[r.utf8Off:])
		r.utf8Off += n
		if r.utf8Off >= len(r.utf8Buf) {
			r.utf8Buf = r.utf8Buf[:0]
			r.utf8Off = 0
		}
		return n, nil
	}
	if r.eof {
		return 0, io.EOF
	}
	if r.readBuf == nil {
		r.readBuf = make([]byte, 16*1024)
	}

	for r.utf8Off >= len(r.utf8Buf) {
		nr, err := r.src.Read(r.readBuf)
		if nr > 0 {
			r.rawBuf = append(r.rawBuf, r.readBuf[:nr]...)
		}
		eofNow := errors.Is(err, io.EOF)
		if err != nil && !eofNow {
			return 0, err
		}

		evenLen := len(r.rawBuf) &^ 1
		if evenLen > 0 {
			pairCount := evenLen / 2
			if cap(r.u16Buf) < pairCount {
				r.u16Buf = make([]uint16, pairCount)
			} else {
				r.u16Buf = r.u16Buf[:pairCount]
			}
			u16 := r.u16Buf
			for i := 0; i < evenLen; i += 2 {
				if r.bigEndian {
					u16[i/2] = uint16(r.rawBuf[i])<<8 | uint16(r.rawBuf[i+1])
				} else {
					u16[i/2] = uint16(r.rawBuf[i]) | uint16(r.rawBuf[i+1])<<8
				}
			}
			// 若末尾是孤立高代理项且尚未到 EOF，则留待下一块配对。
			consumeBytes := evenLen
			if !eofNow && len(u16) > 0 {
				last := u16[len(u16)-1]
				if last >= 0xD800 && last <= 0xDBFF {
					u16 = u16[:len(u16)-1]
					consumeBytes -= 2
				}
			}
			r.utf8Buf = r.utf8Buf[:0]
			r.utf8Off = 0
			for i := 0; i < len(u16); i++ {
				v := u16[i]
				switch {
				case v < 0xD800 || v >= 0xE000:
					r.utf8Buf = utf8.AppendRune(r.utf8Buf, rune(v))
				case v >= 0xD800 && v <= 0xDBFF:
					// 高代理项后必须紧跟低代理项，否则视为损坏文本。
					if i+1 < len(u16) && u16[i+1] >= 0xDC00 && u16[i+1] <= 0xDFFF {
						r.utf8Buf = utf8.AppendRune(r.utf8Buf, utf16.DecodeRune(rune(v), rune(u16[i+1])))
						i++
						continue
					}
					return 0, fmt.Errorf("目录树文本包含不完整的 UTF-16 代理对")
				default:
					return 0, fmt.Errorf("目录树文本包含孤立 UTF-16 低代理项")
				}
			}
			if consumeBytes > 0 {
				copy(r.rawBuf, r.rawBuf[consumeBytes:])
				r.rawBuf = r.rawBuf[:len(r.rawBuf)-consumeBytes]
			}
		}

		if eofNow {
			if len(r.rawBuf)%2 != 0 {
				return 0, fmt.Errorf("目录树文本末尾存在截断的 UTF-16 字节")
			}
			r.eof = true
			break
		}
	}

	if r.utf8Off >= len(r.utf8Buf) {
		return 0, io.EOF
	}
	n := copy(p, r.utf8Buf[r.utf8Off:])
	r.utf8Off += n
	if r.utf8Off >= len(r.utf8Buf) {
		r.utf8Buf = r.utf8Buf[:0]
		r.utf8Off = 0
	}
	return n, nil
}

// --- 目录树流式解析（单步前瞻 + 显式栈） ---

type treeNode struct {
	depth int
	name  string
}

func walkTreeStream(ctx context.Context, r io.Reader, sourceDir string, onItem func(MediaItem) error) error {
	scanner := bufio.NewScanner(r)
	// 允许超长路径名行（最高 1MB）
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	normSource := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(sourceDir), "/"))
	var stack []treeNode
	var prev *treeNode

	emitLeaf := func(leaf treeNode) error {
		for len(stack) > 0 && stack[len(stack)-1].depth >= leaf.depth {
			stack = stack[:len(stack)-1]
		}
		segs := make([]string, 0, len(stack)+1)
		for _, n := range stack {
			segs = append(segs, n.name)
		}
		segs = append(segs, leaf.name)

		for _, s := range segs {
			if InvalidEntryName(s) || SkipBaseFile(s) {
				return nil
			}
		}
		fullPath := "/" + strings.Join(segs, "/")
		rel, ok := stripTreeSourcePrefix(normSource, fullPath)
		if !ok {
			return nil
		}
		return onItem(MediaItem{
			RelPath: rel,
			FullID:  fullPath,
			Name:    leaf.name,
			Size:    -1,
		})
	}

	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Text()
		if !utf8.ValidString(line) || strings.ContainsRune(line, 0) {
			return fmt.Errorf("目录树第 %d 行包含无效字符", lineNumber)
		}
		depth, name, err := parseTreeLine(line)
		if err != nil {
			return fmt.Errorf("目录树第 %d 行: %w", lineNumber, err)
		}
		if name == "" {
			continue
		}
		cur := treeNode{depth: depth, name: name}
		if prev == nil {
			prev = &cur
			continue
		}
		if cur.depth > prev.depth {
			// 下一行更深：prev 必为目录，弹出同层或更深旧节点后压栈。
			for len(stack) > 0 && stack[len(stack)-1].depth >= prev.depth {
				stack = stack[:len(stack)-1]
			}
			stack = append(stack, *prev)
		} else {
			if err := emitLeaf(*prev); err != nil {
				return err
			}
		}
		prev = &cur
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("解析目录树文本失败: %w", err)
	}
	if prev != nil {
		if err := emitLeaf(*prev); err != nil {
			return err
		}
	}
	return nil
}

func stripTreeSourcePrefix(sourceDir, fullPath string) (string, bool) {
	if sourceDir == "/" {
		rel := strings.TrimLeft(fullPath, "/")
		if rel == "" {
			return "", false
		}
		return rel, true
	}
	prefix := sourceDir + "/"
	if !strings.HasPrefix(fullPath, prefix) {
		return "", false
	}
	rel := strings.TrimPrefix(fullPath, prefix)
	if rel == "" {
		return "", false
	}
	return rel, true
}

// parseTreeLine 解析单行目录树文本，兼容 115 官方导出（|—— / | |—— / |   |——）与 Unicode tree（├── / └──）格式。
func parseTreeLine(line string) (depth int, name string, err error) {
	line = strings.TrimRight(line, "\r\n")
	// 去除可能残留在行首的 UTF-8 BOM
	line = strings.TrimPrefix(line, "\uFEFF")
	if strings.TrimSpace(line) == "" {
		return 0, "", nil
	}

	i := 0
	indent := 0
	for i < len(line) {
		ru, size := utf8.DecodeRuneInString(line[i:])
		switch ru {
		case ' ':
			indent++
			i += size
		case '\t':
			indent += 4
			i += size
		case '|', '│':
			rest := line[i+size:]
			// 检查是否为 "|——" / "|──" / "|-" 分支引导符
			if branchEnd, matched := matchPipeBranch(rest); matched {
				nodeName := strings.TrimRight(rest[branchEnd:], " \t")
				if nodeName == "" {
					return 0, "", errors.New("条目不完整")
				}
				return indent + 1, nodeName, nil
			}
			indent++
			i += size
		case '├', '└':
			rest := line[i+size:]
			branchEnd := consumeTreeConnectors(rest)
			nodeName := strings.TrimRight(rest[branchEnd:], " \t")
			if nodeName == "" {
				return 0, "", errors.New("条目不完整")
			}
			return indent + 1, nodeName, nil
		default:
			// 无分支符（如根行 "media" 或纯缩进格式）
			nodeName := strings.TrimRight(line[i:], " \t")
			return indent, nodeName, nil
		}
	}
	return 0, "", nil
}

// matchPipeBranch 匹配 '|' 或 '│' 后的分支连线（如 "——"、"──"、"---" 等），
// 避免误伤以 '-' 开头的合法文件名。
func matchPipeBranch(rest string) (int, bool) {
	pos := 0
	hasUnicodeDash := false
	asciiDashCount := 0

	for pos < len(rest) {
		ru, size := utf8.DecodeRuneInString(rest[pos:])
		if ru == '─' || ru == '—' {
			hasUnicodeDash = true
			pos += size
			continue
		}
		if ru == '-' && !hasUnicodeDash && asciiDashCount < 3 {
			asciiDashCount++
			pos += size
			continue
		}
		break
	}
	if !hasUnicodeDash && asciiDashCount == 0 {
		return 0, false
	}
	// 仅消费连线符后最多 1 个视觉分隔空格
	if pos < len(rest) && rest[pos] == ' ' {
		pos++
	}
	return pos, true
}

func consumeTreeConnectors(rest string) int {
	pos := 0
	for pos < len(rest) {
		ru, size := utf8.DecodeRuneInString(rest[pos:])
		if ru == '─' || ru == '—' || ru == '-' {
			pos += size
			continue
		}
		break
	}
	if pos < len(rest) && rest[pos] == ' ' {
		pos++
	}
	return pos
}
