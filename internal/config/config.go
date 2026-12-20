package config

import (
	"bytes"
	"fmt"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/robfig/cron/v3"
	"gopkg.in/yaml.v3"

	"strm-gen/internal/auth"
)

// Config 是应用的顶层配置。
type Config struct {
	Server ServerConfig `yaml:"server" json:"server"`
	Alist  AlistConfig  `yaml:"alist" json:"alist"`
	Tasks  []TaskConfig `yaml:"tasks" json:"tasks"`
}

// ServerConfig 描述 HTTP 服务与 WebUI 登录认证配置。
type ServerConfig struct {
	Listen string     `yaml:"listen" json:"listen"`                 // HTTP 监听地址，默认 :8080
	Auth   AuthConfig `yaml:"auth,omitempty" json:"auth,omitempty"` // 登录认证设置
}

// AuthConfig 描述管理员登录与 API Key 鉴权配置。
// PasswordHash 带有 json:"-"，绝不通过 HTTP 配置接口暴露或被普通配置保存覆盖。
type AuthConfig struct {
	Enabled      *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`             // 是否开启登录认证；未配置且无密码时进入首次引导
	Username     string `yaml:"username,omitempty" json:"username,omitempty"`           // 管理员用户名，默认 admin
	PasswordHash string `yaml:"password_hash,omitempty" json:"-"`                       // PBKDF2-SHA256 密码哈希
	SessionHours int    `yaml:"session_hours,omitempty" json:"session_hours,omitempty"` // 记住登录的会话有效期（小时），默认 168
	APIKey       string `yaml:"api_key,omitempty" json:"api_key,omitempty"`             // 可选脚本调用 Bearer API Key
}

// EffectiveUsername 返回生效的管理员用户名（默认 admin）。
func (a AuthConfig) EffectiveUsername() string {
	if u := strings.TrimSpace(a.Username); u != "" {
		return u
	}
	return "admin"
}

// EffectiveSessionHours 返回有效的会话保持小时数（默认 168 小时 / 7 天）。
func (a AuthConfig) EffectiveSessionHours() int {
	if a.SessionHours <= 0 {
		return 168
	}
	if a.SessionHours > 8760 {
		return 8760
	}
	return a.SessionHours
}

// AlistConfig 描述 OpenList/Alist 服务器连接，仅支持令牌认证。
type AlistConfig struct {
	BaseURL   string `yaml:"base_url" json:"base_url"`     // 服务器地址，如 https://alist.example.com
	Token     string `yaml:"token" json:"token"`           // 永久令牌
	WaitTime  int    `yaml:"wait_time" json:"wait_time"`   // API 请求最小间隔，毫秒；0 表示不限速
	UserAgent string `yaml:"user_agent" json:"user_agent"` // HTTP User-Agent；115 等网盘会按 UA 校验下载签名，留空用默认
}

// HTTPAuthConfig 描述访问 HTTP(S) 目录树或 HTTP 伴生文件时的可选鉴权配置。
// 内网免鉴权场景下可全部留空。
type HTTPAuthConfig struct {
	Username string `yaml:"username,omitempty" json:"username,omitempty"` // Basic Auth 用户名（可选）
	Password string `yaml:"password,omitempty" json:"password,omitempty"` // Basic Auth 密码（可选）
	Header   string `yaml:"header,omitempty" json:"header,omitempty"`     // 自定义 Authorization 请求头，如 "Bearer xxx"（优先于 Basic Auth）
}

// IsEmpty 返回该鉴权配置是否为空。
func (a *HTTPAuthConfig) IsEmpty() bool {
	if a == nil {
		return true
	}
	return strings.TrimSpace(a.Username) == "" &&
		a.Password == "" &&
		strings.TrimSpace(a.Header) == ""
}

// Clone 返回鉴权配置的深拷贝。
func (a *HTTPAuthConfig) Clone() *HTTPAuthConfig {
	if a == nil {
		return nil
	}
	cp := *a
	return &cp
}

// DefaultUserAgent 默认 UA。Go 默认 UA (Go-http-client) 会被 115 网盘的
// 下载签名校验拒绝（403 invalid signature），因此默认使用浏览器 UA。
const DefaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"

// 数据源类型。
const (
	SourceOpenList = "openlist" // 数据源 A：OpenList/Alist API
	SourceTree115  = "tree_115" // 数据源 B：115 导出目录树文本
	SourceLocalFS  = "local_fs" // 数据源 C：本地/NFS/SMB 挂载目录
)

// STRM 内容模式。
const (
	// 数据源 A（openlist）模式
	ModeAlistURL    = "alist_url"    // OpenList 下载直链 {base_url}/d/...?sign=...
	ModeAlistPath   = "alist_path"   // OpenList 内部路径
	ModePathReplace = "path_replace" // 路径/URL 前缀替换（三源通用）

	// 数据源 B（tree_115）与数据源 C（local_fs）通用模式
	ModeHTTPURL = "http_url" // HTTP(S) 访问链接（public_url + 相对路径）
	ModeRawPath = "raw_path" // 原始路径（目录树内路径或本地路径）
)

var validSourceTypes = map[string]bool{
	SourceOpenList: true,
	SourceTree115:  true,
	SourceLocalFS:  true,
}

var openListModes = map[string]bool{
	ModeAlistURL:    true,
	ModeAlistPath:   true,
	ModePathReplace: true,
}

var genericModes = map[string]bool{
	ModeHTTPURL:     true,
	ModeRawPath:     true,
	ModePathReplace: true,
}

// cronParser 与 app 层调度器一致（6 段带秒），用于保存配置前预校验 cron 表达式，
// 避免非法表达式保存成功但任务静默不被注册。
var cronParser = cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// TaskConfig 描述一个 STRM 生成任务。
type TaskConfig struct {
	ID         string `yaml:"id" json:"id"`
	Name       string `yaml:"name" json:"name"`
	Enabled    *bool  `yaml:"enabled" json:"enabled"`                             // 是否启用，默认 true；禁用时定时/手动均不运行
	SourceType string `yaml:"source_type,omitempty" json:"source_type,omitempty"` // 数据源类型：openlist（默认）/ tree_115 / local_fs
	Cron       string `yaml:"cron" json:"cron"`                                   // 6 段 cron（带秒），留空表示仅手动触发
	SourceDir  string `yaml:"source_dir" json:"source_dir"`                       // openlist 远端目录 / tree_115 树内根前缀 / local_fs 本地绝对路径
	TargetDir  string `yaml:"target_dir" json:"target_dir"`                       // 本地 strm 输出目录
	Mode       string `yaml:"mode" json:"mode"`

	// 共享输出映射字段
	PublicURL string `yaml:"public_url,omitempty" json:"public_url,omitempty"` // openlist(alist_url) 覆盖公网地址 / tree_115 & local_fs(http_url) 的 HTTP 访问前缀
	URLPrefix string `yaml:"url_prefix,omitempty" json:"url_prefix,omitempty"` // path_replace：被替换前缀（tree_115/local_fs 留空默认使用 source_dir）
	PrefixTo  string `yaml:"prefix_to,omitempty" json:"prefix_to,omitempty"`   // path_replace：替换为的目标前缀（支持本地路径或 http(s):// 链接）
	URLEncode *bool  `yaml:"url_encode,omitempty" json:"url_encode,omitempty"` // 路径是否按段 URL 编码
	WithSign  bool   `yaml:"with_sign,omitempty" json:"with_sign,omitempty"`   // openlist(path_replace)：URL 末尾是否附加签名（?sign=）

	// 数据源 B（tree_115）专属字段
	TreeFile string          `yaml:"tree_file,omitempty" json:"tree_file,omitempty"` // 目录树位置：本地路径/glob、http(s):// 直链或 openlist:/// 路径
	HTTPAuth *HTTPAuthConfig `yaml:"http_auth,omitempty" json:"http_auth,omitempty"` // 访问 HTTP(S) 目录树或伴生文件时的可选鉴权（免鉴权可留空）

	// 数据源 C（local_fs）专属字段
	SentinelFile string `yaml:"sentinel_file,omitempty" json:"sentinel_file,omitempty"` // 挂载点哨兵文件，缺失时中止任务并阻断 sync_delete
	SkipSymlinks *bool  `yaml:"skip_symlinks,omitempty" json:"skip_symlinks,omitempty"` // 是否跳过符号链接，默认 true

	// 通用执行与保护策略
	Overwrite          bool           `yaml:"overwrite" json:"overwrite"`
	Concurrency        int            `yaml:"concurrency" json:"concurrency"`
	VideoExts          []string       `yaml:"video_exts" json:"video_exts"`                                           // 留空使用默认视频后缀
	SyncDelete         bool           `yaml:"sync_delete" json:"sync_delete"`                                         // 删除远端已不存在的本地 strm
	MinVideosForDelete int            `yaml:"min_videos_for_delete,omitempty" json:"min_videos_for_delete,omitempty"` // 触发 sync_delete 的最低扫描视频数，默认 1
	OnlyNew            bool           `yaml:"only_new" json:"only_new"`                                               // 仅处理基线后新增/变化的文件
	Download           DownloadConfig `yaml:"download" json:"download"`                                               // 伴生文件下载/拷贝
}

// DownloadConfig 描述伴生文件（字幕/图片/NFO 等）下载。
type DownloadConfig struct {
	Enable      bool     `yaml:"enable" json:"enable"`
	Subtitle    bool     `yaml:"subtitle" json:"subtitle"`   // .ass .srt .ssa .sub
	Image       bool     `yaml:"image" json:"image"`         // .png .jpg .jpeg
	Nfo         bool     `yaml:"nfo" json:"nfo"`             // .nfo
	OtherExt    []string `yaml:"other_ext" json:"other_ext"` // 自定义后缀
	Concurrency int      `yaml:"concurrency" json:"concurrency"`
}

// DefaultVideoExts 是默认的视频文件后缀。
var DefaultVideoExts = []string{
	".mp4", ".mkv", ".flv", ".avi", ".wmv",
	".ts", ".rmvb", ".webm", ".mpg", ".m2ts", ".mov",
}

// 伴生文件默认后缀。
var (
	SubtitleExts = []string{".ass", ".srt", ".ssa", ".sub"}
	ImageExts    = []string{".png", ".jpg", ".jpeg"}
	NfoExts      = []string{".nfo"}
)

// IsEnabled 返回任务是否启用（默认启用）。
func (t *TaskConfig) IsEnabled() bool {
	return t.Enabled == nil || *t.Enabled
}

// EffectiveSourceType 返回任务生效的数据源类型（默认 openlist）。
func (t *TaskConfig) EffectiveSourceType() string {
	if s := strings.TrimSpace(t.SourceType); s != "" {
		return s
	}
	return SourceOpenList
}

// EncodeEnabled 返回 HTTP 链接模式下是否做逐段 URL 编码（默认开启）。
func (t *TaskConfig) EncodeEnabled() bool {
	return t.URLEncode == nil || *t.URLEncode
}

// PathReplaceEncodeEnabled 返回 path_replace 模式下是否做逐段 URL 编码。
// 显式指定 url_encode 时完全遵从用户配置；未指定时 openlist 默认开启，
// tree_115 / local_fs 仅在 prefix_to 为 http(s):// 链接时默认开启，本地路径默认不编码。
func (t *TaskConfig) PathReplaceEncodeEnabled() bool {
	if t.URLEncode != nil {
		return *t.URLEncode
	}
	if t.EffectiveSourceType() == SourceOpenList {
		return true
	}
	return IsHTTPPrefix(t.PrefixTo)
}

// SkipSymlinksEnabled 返回 local_fs 扫描是否跳过符号链接（默认开启）。
func (t *TaskConfig) SkipSymlinksEnabled() bool {
	return t.SkipSymlinks == nil || *t.SkipSymlinks
}

// MinVideosGuard 返回执行 sync_delete 前要求的最小扫描视频数（最小为 1）。
func (t *TaskConfig) MinVideosGuard() int {
	if t.MinVideosForDelete <= 0 {
		return 1
	}
	return t.MinVideosForDelete
}

// Exts 返回任务生效的视频后缀列表（统一小写、补点号）。
func (t *TaskConfig) Exts() []string {
	exts := t.VideoExts
	if len(exts) == 0 {
		exts = DefaultVideoExts
	}
	return normalizeExts(exts)
}

// DownloadExts 返回需要下载的伴生文件后缀集合。
func (t *TaskConfig) DownloadExts() map[string]bool {
	out := map[string]bool{}
	if !t.Download.Enable {
		return out
	}
	add := func(exts []string) {
		for _, e := range normalizeExts(exts) {
			out[e] = true
		}
	}
	if t.Download.Subtitle {
		add(SubtitleExts)
	}
	if t.Download.Image {
		add(ImageExts)
	}
	if t.Download.Nfo {
		add(NfoExts)
	}
	add(t.Download.OtherExt)
	return out
}

func normalizeExts(exts []string) []string {
	out := make([]string, 0, len(exts))
	for _, e := range exts {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		out = append(out, e)
	}
	return out
}

// IsHTTPPrefix 判断字符串是否以 http:// 或 https:// 开头（大小写不敏感）。
func IsHTTPPrefix(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")
}

// IsHTTPTreeFile 判断 tree_file 是否为 HTTP(S) 链接。
func IsHTTPTreeFile(raw string) bool {
	return IsHTTPPrefix(raw)
}

// IsOpenListTreeFile 判断 tree_file 是否为 openlist:// 协议路径。
func IsOpenListTreeFile(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "openlist://")
}

// ParseOpenListTreePath 解析 openlist:///dir/file_or_glob 形式的路径，返回规范化后的 OpenList 内部路径。
func ParseOpenListTreePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if !IsOpenListTreeFile(trimmed) {
		return "", fmt.Errorf("必须以 openlist:// 开头")
	}
	rest := trimmed[len("openlist://"):]
	if !strings.HasPrefix(rest, "/") {
		return "", fmt.Errorf("openlist:// 后必须紧跟以 / 开头的 OpenList 内部路径（例如 openlist:///115/目录树/*_目录树.txt）")
	}
	clean := path.Clean(rest)
	if clean == "/" || clean == "." || strings.HasSuffix(rest, "/") {
		return "", fmt.Errorf("openlist:// 目录树路径必须指向具体文件或文件名通配符")
	}
	return clean, nil
}

// NormalizeBaseURL 清理首尾空白与末尾斜杠；非空且未带协议时默认补 https://。
func NormalizeBaseURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		return ""
	}
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	return strings.TrimRight(u, "/")
}

// ValidateHTTPAuth 校验任务级可选 HTTP 鉴权配置。
func ValidateHTTPAuth(a *HTTPAuthConfig) error {
	if a.IsEmpty() {
		return nil
	}
	if strings.ContainsAny(a.Header, "\r\n") {
		return fmt.Errorf("http_auth.header 不能包含换行符")
	}
	if strings.TrimSpace(a.Header) == "" && strings.TrimSpace(a.Username) == "" && a.Password != "" {
		return fmt.Errorf("配置 http_auth.password 时必须同时填写 http_auth.username（或改用 http_auth.header）")
	}
	return nil
}

// ValidateHTTPURL 校验字符串是否为有效的 http(s) 地址。
func ValidateHTTPURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("必须为有效的 http(s) 地址")
	}
	return nil
}

// ValidateHTTPPrefixURL 校验用作路径拼接前缀的 http(s) 地址（不允许携带查询参数或片段）。
func ValidateHTTPPrefixURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("必须为有效的 http(s) 地址")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(trimmed, "#") {
		return fmt.Errorf("前缀地址不能包含查询参数（?）或片段（#）")
	}
	return nil
}

// SameOriginURL 判断两个 HTTP(S) URL 是否同源（scheme 与 host:port 大小写不敏感一致）。
func SameOriginURL(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil || ua.Scheme == "" || ua.Host == "" || ub.Scheme == "" || ub.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

func cleanGenericPathPrefix(raw string, isLocalFS bool) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if IsHTTPPrefix(s) {
		return strings.TrimRight(s, "/")
	}
	if isLocalFS {
		return filepath.Clean(s)
	}
	if strings.HasPrefix(s, "/") {
		return path.Clean(s)
	}
	return strings.TrimRight(s, "/")
}

func isRootDir(p string) bool {
	clean := filepath.Clean(p)
	return filepath.Dir(clean) == clean
}

// pathOverlap 判断两个目录是否相同或互为祖先（用于 sync_delete 的 target_dir 冲突检测）。
func pathOverlap(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	return isAncestorDir(a, b) || isAncestorDir(b, a)
}

func isAncestorDir(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Validate 校验配置，返回第一个错误。
func (c *Config) Validate() error {
	if _, err := net.ResolveTCPAddr("tcp", c.Server.Listen); err != nil {
		return fmt.Errorf("server.listen 非法: %w", err)
	}
	if c.Server.Auth.PasswordHash != "" && !auth.IsValidHash(c.Server.Auth.PasswordHash) {
		return fmt.Errorf("server.auth.password_hash 格式非法")
	}
	if c.Server.Auth.SessionHours < 0 || c.Server.Auth.SessionHours > 8760 {
		return fmt.Errorf("server.auth.session_hours 必须在 0~8760 之间")
	}

	if strings.TrimSpace(c.Alist.BaseURL) != "" {
		if err := ValidateHTTPURL(NormalizeBaseURL(c.Alist.BaseURL)); err != nil {
			return fmt.Errorf("alist.base_url 非法: %w", err)
		}
	}

	needAlist := false
	seen := map[string]bool{}

	for i, t := range c.Tasks {
		if strings.TrimSpace(t.ID) == "" {
			return fmt.Errorf("tasks[%d]: id 不能为空", i)
		}
		if t.ID != strings.TrimSpace(t.ID) || t.ID == "." || t.ID == ".." || strings.ContainsAny(t.ID, "/\\") {
			return fmt.Errorf("tasks[%d]: id %q 不能包含空白或路径分隔符", i, t.ID)
		}
		if seen[t.ID] {
			return fmt.Errorf("tasks[%d]: id %q 重复", i, t.ID)
		}
		seen[t.ID] = true

		if strings.TrimSpace(t.TargetDir) == "" {
			return fmt.Errorf("task %q: target_dir 不能为空", t.ID)
		}
		if !filepath.IsAbs(t.TargetDir) {
			return fmt.Errorf("task %q: target_dir %q 必须为绝对路径", t.ID, t.TargetDir)
		}
		if isRootDir(t.TargetDir) {
			return fmt.Errorf("task %q: target_dir 不能为文件系统根目录 %q", t.ID, t.TargetDir)
		}
		if t.MinVideosForDelete < 0 {
			return fmt.Errorf("task %q: min_videos_for_delete 不能为负数", t.ID)
		}
		if t.Cron != "" {
			if _, err := cronParser.Parse(t.Cron); err != nil {
				return fmt.Errorf("task %q: cron 表达式非法: %w", t.ID, err)
			}
		}

		srcType := t.EffectiveSourceType()
		if !validSourceTypes[srcType] {
			return fmt.Errorf("task %q: 非法 source_type %q", t.ID, t.SourceType)
		}

		switch srcType {
		case SourceOpenList:
			if err := validateOpenListTask(t); err != nil {
				return err
			}
			if t.IsEnabled() {
				needAlist = true
			}
		case SourceTree115:
			if err := validateTree115Task(t); err != nil {
				return err
			}
			if t.IsEnabled() && IsOpenListTreeFile(t.TreeFile) {
				needAlist = true
			}
		case SourceLocalFS:
			if err := validateLocalFSTask(t); err != nil {
				return err
			}
		}
	}

	if needAlist {
		if strings.TrimSpace(c.Alist.BaseURL) == "" {
			return fmt.Errorf("存在启用中的 OpenList 任务或 openlist:// 目录树任务，alist.base_url 不能为空")
		}
		if strings.TrimSpace(c.Alist.Token) == "" {
			return fmt.Errorf("存在启用中的 OpenList 任务或 openlist:// 目录树任务，alist.token 不能为空（仅支持令牌认证）")
		}
	}

	// 开启 sync_delete 的任务会删除 target_dir 下不属于自己的 strm，
	// 与任何其他启用中的任务目录重叠（无论对方是否开启 sync_delete）都会误删其产物，必须禁止。
	// 禁用的任务不参与校验：其不会运行，重新启用时需再次保存并触发本校验。
	for i := range c.Tasks {
		if !c.Tasks[i].SyncDelete || !c.Tasks[i].IsEnabled() {
			continue
		}
		for j := range c.Tasks {
			if i == j || !c.Tasks[j].IsEnabled() {
				continue
			}
			if pathOverlap(c.Tasks[i].TargetDir, c.Tasks[j].TargetDir) {
				return fmt.Errorf("task %q 开启了 sync_delete，与 task %q 的 target_dir 重叠（%s 与 %s），会误删其产物",
					c.Tasks[i].ID, c.Tasks[j].ID, c.Tasks[i].TargetDir, c.Tasks[j].TargetDir)
			}
		}
	}
	return nil
}

func validateOpenListTask(t TaskConfig) error {
	if strings.TrimSpace(t.SourceDir) == "" {
		return fmt.Errorf("task %q: source_dir 不能为空", t.ID)
	}
	if !strings.HasPrefix(t.SourceDir, "/") {
		return fmt.Errorf("task %q: source_dir %q 必须以 / 开头", t.ID, t.SourceDir)
	}
	if strings.TrimSpace(t.TreeFile) != "" || !t.HTTPAuth.IsEmpty() ||
		strings.TrimSpace(t.SentinelFile) != "" || t.SkipSymlinks != nil {
		return fmt.Errorf("task %q: openlist 数据源不能配置其他数据源专属字段", t.ID)
	}
	mode := t.Mode
	if mode == "" {
		mode = ModeAlistURL
	}
	if !openListModes[mode] {
		return fmt.Errorf("task %q: 非法 mode %q", t.ID, t.Mode)
	}
	if mode == ModePathReplace && strings.TrimSpace(t.URLPrefix) == "" {
		return fmt.Errorf("task %q: path_replace 模式必须配置 url_prefix", t.ID)
	}
	if t.WithSign && mode != ModePathReplace {
		return fmt.Errorf("task %q: with_sign 仅 path_replace 模式可用", t.ID)
	}
	if t.PublicURL != "" {
		if mode != ModeAlistURL {
			return fmt.Errorf("task %q: public_url 仅 alist_url 模式可用", t.ID)
		}
		if !IsHTTPPrefix(t.PublicURL) {
			return fmt.Errorf("task %q: public_url 必须以 http:// 或 https:// 开头", t.ID)
		}
		if err := ValidateHTTPURL(t.PublicURL); err != nil {
			return fmt.Errorf("task %q: public_url %w", t.ID, err)
		}
	}
	return nil
}

func validateTree115Task(t TaskConfig) error {
	treeFile := strings.TrimSpace(t.TreeFile)
	if treeFile == "" {
		return fmt.Errorf("task %q: tree_115 数据源必须配置 tree_file", t.ID)
	}
	switch {
	case IsHTTPTreeFile(treeFile):
		if err := ValidateHTTPURL(treeFile); err != nil {
			return fmt.Errorf("task %q: tree_file %w", t.ID, err)
		}
	case IsOpenListTreeFile(treeFile):
		if _, err := ParseOpenListTreePath(treeFile); err != nil {
			return fmt.Errorf("task %q: tree_file %w", t.ID, err)
		}
	}
	if err := ValidateHTTPAuth(t.HTTPAuth); err != nil {
		return fmt.Errorf("task %q: %w", t.ID, err)
	}
	if strings.TrimSpace(t.SourceDir) == "" {
		return fmt.Errorf("task %q: source_dir 不能为空", t.ID)
	}
	if !strings.HasPrefix(t.SourceDir, "/") {
		return fmt.Errorf("task %q: source_dir %q 必须以 / 开头", t.ID, t.SourceDir)
	}
	if t.WithSign || strings.TrimSpace(t.SentinelFile) != "" || t.SkipSymlinks != nil {
		return fmt.Errorf("task %q: tree_115 数据源不能配置其他数据源专属字段", t.ID)
	}
	mode := t.Mode
	if mode == "" {
		mode = ModeHTTPURL
	}
	if !genericModes[mode] {
		return fmt.Errorf("task %q: tree_115 不支持 mode %q（可选 http_url / raw_path / path_replace）", t.ID, t.Mode)
	}
	if err := validateGenericOutputMode(t, mode, true); err != nil {
		return err
	}
	if IsHTTPTreeFile(treeFile) && t.Download.Enable && !t.HTTPAuth.IsEmpty() {
		var outHTTP string
		switch mode {
		case ModeHTTPURL:
			outHTTP = strings.TrimSpace(t.PublicURL)
		case ModePathReplace:
			if IsHTTPPrefix(t.PrefixTo) {
				outHTTP = strings.TrimSpace(t.PrefixTo)
			}
		}
		if outHTTP != "" && !SameOriginURL(treeFile, outHTTP) {
			return fmt.Errorf("task %q: 开启伴生下载且配置 http_auth 时，HTTP 目录树与 HTTP 输出前缀必须同源，防止凭据跨站泄漏（不同源请将目录树改为本地路径或 openlist://）", t.ID)
		}
	}
	return nil
}

func validateLocalFSTask(t TaskConfig) error {
	if strings.TrimSpace(t.SourceDir) == "" {
		return fmt.Errorf("task %q: source_dir 不能为空", t.ID)
	}
	if !filepath.IsAbs(t.SourceDir) {
		return fmt.Errorf("task %q: local_fs 数据源 source_dir %q 必须为本地绝对路径", t.ID, t.SourceDir)
	}
	if strings.TrimSpace(t.TreeFile) != "" || !t.HTTPAuth.IsEmpty() || t.WithSign {
		return fmt.Errorf("task %q: local_fs 数据源不能配置其他数据源专属字段", t.ID)
	}
	if strings.TrimSpace(t.SentinelFile) != "" && !filepath.IsAbs(t.SentinelFile) {
		return fmt.Errorf("task %q: sentinel_file %q 必须为绝对路径", t.ID, t.SentinelFile)
	}
	mode := t.Mode
	if mode == "" {
		mode = ModeHTTPURL
	}
	if !genericModes[mode] {
		return fmt.Errorf("task %q: local_fs 不支持 mode %q（可选 http_url / raw_path / path_replace）", t.ID, t.Mode)
	}
	return validateGenericOutputMode(t, mode, false)
}

func validateGenericOutputMode(t TaskConfig, mode string, requireSlashURLPrefix bool) error {
	switch mode {
	case ModeHTTPURL:
		if strings.TrimSpace(t.PublicURL) == "" {
			return fmt.Errorf("task %q: http_url 模式必须配置 public_url", t.ID)
		}
		if err := ValidateHTTPPrefixURL(t.PublicURL); err != nil {
			return fmt.Errorf("task %q: public_url %w", t.ID, err)
		}
		if strings.TrimSpace(t.URLPrefix) != "" || strings.TrimSpace(t.PrefixTo) != "" {
			return fmt.Errorf("task %q: http_url 模式不能配置 url_prefix / prefix_to", t.ID)
		}
	case ModeRawPath:
		if strings.TrimSpace(t.PublicURL) != "" || strings.TrimSpace(t.URLPrefix) != "" || strings.TrimSpace(t.PrefixTo) != "" {
			return fmt.Errorf("task %q: raw_path 模式不能配置 public_url / url_prefix / prefix_to", t.ID)
		}
	case ModePathReplace:
		if strings.TrimSpace(t.PublicURL) != "" {
			return fmt.Errorf("task %q: path_replace 模式不能配置 public_url", t.ID)
		}
		if up := strings.TrimSpace(t.URLPrefix); up != "" {
			if requireSlashURLPrefix && !strings.HasPrefix(up, "/") {
				return fmt.Errorf("task %q: url_prefix %q 必须以 / 开头", t.ID, t.URLPrefix)
			}
			var normSrc, normUp string
			if requireSlashURLPrefix {
				normSrc = path.Clean(strings.TrimSpace(t.SourceDir))
				normUp = path.Clean(up)
			} else {
				normSrc = filepath.ToSlash(filepath.Clean(strings.TrimSpace(t.SourceDir)))
				normUp = filepath.ToSlash(filepath.Clean(up))
			}
			trimUp := strings.TrimRight(normUp, "/")
			matched := (trimUp == "" && strings.HasPrefix(normSrc, "/")) ||
				normSrc == trimUp ||
				strings.HasPrefix(normSrc, trimUp+"/")
			if !matched {
				return fmt.Errorf("task %q: url_prefix %q 必须为 source_dir %q 的前缀（或留空默认替换 source_dir）", t.ID, t.URLPrefix, t.SourceDir)
			}
		}
		if pt := strings.TrimSpace(t.PrefixTo); IsHTTPPrefix(pt) {
			if err := ValidateHTTPPrefixURL(pt); err != nil {
				return fmt.Errorf("task %q: prefix_to %w", t.ID, err)
			}
		}
	}
	return nil
}

// Normalize 填充默认值并规范化路径与 URL。
func (c *Config) Normalize() {
	if c.Server.Listen == "" {
		c.Server.Listen = ":8080"
	}
	c.Server.Auth.Username = strings.TrimSpace(c.Server.Auth.Username)
	c.Server.Auth.APIKey = strings.TrimSpace(c.Server.Auth.APIKey)

	c.Alist.BaseURL = NormalizeBaseURL(c.Alist.BaseURL)
	if c.Alist.UserAgent == "" {
		c.Alist.UserAgent = DefaultUserAgent
	}
	if c.Alist.WaitTime < 0 {
		c.Alist.WaitTime = 0
	}

	for i := range c.Tasks {
		t := &c.Tasks[i]
		if t.Name == "" {
			t.Name = t.ID
		}
		t.SourceType = t.EffectiveSourceType()

		t.SourceDir = strings.TrimSpace(t.SourceDir)
		switch t.SourceType {
		case SourceLocalFS:
			if t.SourceDir != "" {
				t.SourceDir = filepath.Clean(t.SourceDir)
			}
		default:
			if strings.HasPrefix(t.SourceDir, "/") {
				t.SourceDir = path.Clean(t.SourceDir)
			}
		}

		t.TargetDir = strings.TrimSpace(t.TargetDir)
		if t.TargetDir != "" {
			t.TargetDir = filepath.Clean(t.TargetDir)
		}

		// 仅 openlist 数据源兼容旧版 mode: local_path -> path_replace。
		if t.SourceType == SourceOpenList && t.Mode == "local_path" {
			t.Mode = ModePathReplace
		}
		if t.Mode == "" {
			switch t.SourceType {
			case SourceOpenList:
				t.Mode = ModeAlistURL
			default:
				t.Mode = ModeHTTPURL
			}
		}

		t.PublicURL = strings.TrimRight(strings.TrimSpace(t.PublicURL), "/")
		if t.SourceType == SourceOpenList {
			t.URLPrefix = strings.TrimSpace(t.URLPrefix)
			t.PrefixTo = strings.TrimSpace(t.PrefixTo)
		} else {
			isLocal := t.SourceType == SourceLocalFS
			t.URLPrefix = cleanGenericPathPrefix(t.URLPrefix, isLocal)
			t.PrefixTo = cleanGenericPathPrefix(t.PrefixTo, isLocal)
		}
		t.TreeFile = strings.TrimSpace(t.TreeFile)
		if t.HTTPAuth != nil {
			t.HTTPAuth.Username = strings.TrimSpace(t.HTTPAuth.Username)
			t.HTTPAuth.Header = strings.TrimSpace(t.HTTPAuth.Header)
			if t.HTTPAuth.IsEmpty() {
				t.HTTPAuth = nil
			}
		}
		t.SentinelFile = strings.TrimSpace(t.SentinelFile)
		if t.SentinelFile != "" {
			t.SentinelFile = filepath.Clean(t.SentinelFile)
		}

		if t.Concurrency <= 0 {
			t.Concurrency = 50
		}
		if t.Download.Enable && t.Download.Concurrency <= 0 {
			t.Download.Concurrency = 5
		}
	}
}

// Task 按 ID 查找任务。
func (c *Config) Task(id string) *TaskConfig {
	for i := range c.Tasks {
		if c.Tasks[i].ID == id {
			return &c.Tasks[i]
		}
	}
	return nil
}

// Load 从文件加载配置并校验。
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // 拒绝未知字段，配置项拼写错误时直接报错而非静默忽略
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("解析配置文件失败: %w", err)
	}
	// 配置文件含 API 令牌与密码哈希，确保仅属主可读写。
	_ = os.Chmod(path, 0o600)
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Save 将配置写回文件。
func Save(path string, cfg *Config) error {
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return err
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	// 原子写（临时文件 + 改名），避免写盘中途崩溃留下截断配置；配置文件含令牌，仅属主可读写。
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
