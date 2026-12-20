package source

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"time"

	"strm-gen/internal/config"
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

// FormatGenericStrmContent 统一生成 tree_115 与 local_fs 的输出内容（http_url / raw_path / path_replace）。
// 当 forceEncodeHTTP 为 true 且最终产出为 http(s):// 链接时，强制对拼接路径段进行 URL 编码（用于伴生文件 HTTP 拉取）。
func FormatGenericStrmContent(task config.TaskConfig, item MediaItem, forceEncodeHTTP bool) (string, error) {
	switch task.Mode {
	case config.ModeHTTPURL:
		if strings.TrimSpace(task.PublicURL) == "" {
			return "", fmt.Errorf("http_url 模式缺少 public_url")
		}
		encode := forceEncodeHTTP || task.EncodeEnabled()
		base, err := formatHTTPPrefix(task.PublicURL, encode)
		if err != nil {
			return "", err
		}
		rel := strings.TrimLeft(item.RelPath, "/")
		if encode {
			rel = EncodePathSegments(rel)
		}
		return base + "/" + rel, nil

	case config.ModeRawPath:
		return filepath.ToSlash(item.FullID), nil

	case config.ModePathReplace:
		full := filepath.ToSlash(item.FullID)
		srcPrefix := strings.TrimSpace(task.URLPrefix)
		if srcPrefix == "" {
			srcPrefix = filepath.ToSlash(strings.TrimSpace(task.SourceDir))
		} else {
			srcPrefix = filepath.ToSlash(srcPrefix)
		}
		if strings.HasPrefix(srcPrefix, "/") {
			srcPrefix = path.Clean(srcPrefix)
		}
		trimSrc := strings.TrimRight(srcPrefix, "/")
		var rest string
		switch {
		case trimSrc == "":
			if !strings.HasPrefix(full, "/") {
				return "", fmt.Errorf("路径 %q 不包含前缀 %q", full, srcPrefix)
			}
			rest = full
		case strings.HasPrefix(full, trimSrc+"/"):
			rest = strings.TrimPrefix(full, trimSrc)
		default:
			return "", fmt.Errorf("路径 %q 不包含前缀 %q", full, srcPrefix)
		}

		prefixTo := strings.TrimSpace(task.PrefixTo)
		encode := task.PathReplaceEncodeEnabled()
		if forceEncodeHTTP && config.IsHTTPPrefix(prefixTo) {
			encode = true
		}
		if encode {
			rest = EncodePathSegments(rest)
		}
		if prefixTo == "" {
			return rest, nil
		}
		if config.IsHTTPPrefix(prefixTo) {
			base, err := formatHTTPPrefix(prefixTo, encode)
			if err != nil {
				return "", err
			}
			return base + rest, nil
		}
		return strings.TrimRight(filepath.ToSlash(prefixTo), "/") + rest, nil
	}
	return "", fmt.Errorf("不支持的 mode %q", task.Mode)
}

func formatHTTPPrefix(raw string, encode bool) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if !encode {
		return trimmed, nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("无效的 HTTP 前缀 %q", SanitizeURLForLog(trimmed))
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(trimmed, "#") {
		return "", fmt.Errorf("HTTP 前缀 %q 不能包含查询参数或片段", SanitizeURLForLog(trimmed))
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if u.RawPath != "" {
		u.RawPath = strings.TrimRight(u.RawPath, "/")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// ApplyHTTPAuth 按需为 HTTP 请求附加任务级可选鉴权头（优先自定义 Authorization 头，其次 Basic Auth）。
func ApplyHTTPAuth(req *http.Request, auth *config.HTTPAuthConfig) {
	if auth == nil || auth.IsEmpty() {
		return
	}
	if h := strings.TrimSpace(auth.Header); h != "" {
		req.Header.Set("Authorization", h)
		return
	}
	if u := strings.TrimSpace(auth.Username); u != "" {
		req.SetBasicAuth(u, auth.Password)
	}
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

// SameOriginURL 判断两个 HTTP(S) URL 规范化后是否同源（scheme 与 host:port 大小写不敏感一致）。
func SameOriginURL(a, b string) bool {
	return config.SameOriginURL(a, b)
}

// NewHTTPClient 创建带跨源重定向鉴权保护的 HTTP 客户端：
// 重定向跳转到非同源地址（含跨端口或子域）时主动剥离 Authorization、Cookie 与 Referer，同时保留 User-Agent。
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: stripAuthOnCrossOriginRedirect,
	}
}

func withSafeRedirect(hc *http.Client) *http.Client {
	if hc == nil {
		return NewHTTPClient(10 * time.Minute)
	}
	if hc.CheckRedirect != nil {
		return hc
	}
	cp := *hc
	cp.CheckRedirect = stripAuthOnCrossOriginRedirect
	return &cp
}

func stripAuthOnCrossOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	cur := req.URL.String()
	for _, prev := range via {
		if !SameOriginURL(cur, prev.URL.String()) {
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			req.Header.Del("Referer")
			break
		}
	}
	return nil
}

// SanitizeURLError 脱敏 *url.Error 中携带的敏感查询参数与认证信息。
func SanitizeURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return &url.Error{Op: ue.Op, URL: SanitizeURLForLog(ue.URL), Err: ue.Err}
	}
	return err
}
