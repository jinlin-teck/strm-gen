package source

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// baseSkipNames 是所有数据源均跳过的系统缩略图目录与元数据文件（全小写）。
var baseSkipNames = map[string]bool{
	"@eadir":    true,
	"thumbs.db": true,
	".ds_store": true,
}

// nasSkipNames 是 local_fs 额外跳过的 NAS 回收站与文件系统保留目录（全小写）。
var nasSkipNames = map[string]bool{
	"#recycle":    true,
	"@recycle":    true,
	".trash":      true,
	".trash-1000": true,
	"lost+found":  true,
}

// SkipBaseFile 判断是否跳过基础系统文件/目录（@eaDir、Thumbs.db、.DS_Store、._*）。
func SkipBaseFile(name string) bool {
	return baseSkipNames[strings.ToLower(name)] || strings.HasPrefix(name, "._")
}

// SkipLocalFSName 判断是否跳过本地/NAS 挂载常见系统文件与回收站目录。
func SkipLocalFSName(name string) bool {
	lower := strings.ToLower(name)
	return baseSkipNames[lower] || nasSkipNames[lower] || strings.HasPrefix(name, "._")
}

// InvalidEntryName 判断目录条目名是否非法（空串、"."、".." 或含路径分隔符）。
func InvalidEntryName(name string) bool {
	return name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\")
}

// IsPathTraversal 判断 filepath.Rel 算出的相对路径是否越出根目录。
// 精确匹配 ".." 或 "../" 前缀，避免误伤 "..foo" 等合法文件名。
func IsPathTraversal(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// EncodePathSegments 按段 URL 编码路径，保留 "/" 分隔符。
func EncodePathSegments(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// JoinSlash 使用正斜杠拼接路径。
func JoinSlash(dir, name string) string {
	if dir == "/" || dir == "" {
		return "/" + strings.TrimLeft(name, "/")
	}
	return strings.TrimRight(dir, "/") + "/" + strings.TrimLeft(name, "/")
}

// EnsureSlash 确保路径以 "/" 开头。
func EnsureSlash(p string) string {
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
}

// CheckOpenListURLPrefix 检查 path_replace 模式的 url_prefix 是否与下载基址匹配。
func CheckOpenListURLPrefix(baseURL, urlPrefix string) error {
	dlBase := baseURL + "/d"
	if !strings.HasPrefix(urlPrefix, dlBase) && !strings.HasPrefix(dlBase, urlPrefix) {
		return fmt.Errorf("url_prefix %q 与下载基址 %q 不匹配，请检查配置", urlPrefix, dlBase)
	}
	return nil
}

// SanitizeURLForLog 去除 URL 中的查询串（如 ?sign=）与 Basic Auth 凭证（user:pass@），
// 防止签名或密码进入日志。解析失败时仍遮蔽查询串与 ://...@ 凭证段。
func SanitizeURLForLog(raw string) string {
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
		hadQuery := u.RawQuery != "" || strings.Contains(raw, "?")
		if u.User != nil {
			u.User = url.User("***")
		}
		u.RawQuery = ""
		u.ForceQuery = false
		out := u.String()
		if hadQuery {
			out += "?..."
		}
		return out
	}
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		raw = raw[:i] + "?..."
	}
	if schemeIdx := strings.Index(raw, "://"); schemeIdx >= 0 {
		rest := raw[schemeIdx+3:]
		slashIdx := strings.IndexByte(rest, '/')
		authority := rest
		suffix := ""
		if slashIdx >= 0 {
			authority = rest[:slashIdx]
			suffix = rest[slashIdx:]
		}
		if atIdx := strings.LastIndexByte(authority, '@'); atIdx >= 0 {
			raw = raw[:schemeIdx+3] + "***@" + authority[atIdx+1:] + suffix
		}
	}
	return raw
}

// SameOriginURL 判断两个 HTTP(S) URL 规范化后是否同源（scheme 与 host 大小写不敏感一致）。
func SameOriginURL(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil || ua.Scheme == "" || ua.Host == "" || ub.Scheme == "" || ub.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// SanitizeURLError 脱敏 *url.Error 中携带的敏感查询参数与认证信息。
func SanitizeURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return &url.Error{Op: ue.Op, URL: SanitizeURLForLog(ue.URL), Err: ue.Err}
	}
	return err
}

// Throttler 保证并发调用之间的最小请求间隔，等待在锁外进行并在 ctx 取消时撤销队尾预留。
type Throttler struct {
	mu      sync.Mutex
	wait    time.Duration
	lastReq time.Time
}

// NewThrottler 创建限速器，waitMs <= 0 时不限速。
func NewThrottler(waitMs int) *Throttler {
	if waitMs < 0 {
		waitMs = 0
	}
	return &Throttler{wait: time.Duration(waitMs) * time.Millisecond}
}

// Wait 等待直到允许发起下一次请求。
func (t *Throttler) Wait(ctx context.Context) error {
	if t == nil || t.wait <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	t.mu.Lock()
	now := time.Now()
	next := t.lastReq.Add(t.wait)
	if now.After(next) {
		next = now
	}
	t.lastReq = next
	t.mu.Unlock()

	delay := time.Until(next)
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		t.mu.Lock()
		if t.lastReq.Equal(next) {
			t.lastReq = next.Add(-t.wait)
		}
		t.mu.Unlock()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
