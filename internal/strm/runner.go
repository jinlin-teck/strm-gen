// Package strm 实现从 OpenList 目录扫描并生成 .strm 文件的核心逻辑。
package strm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"openlist-strm/internal/alist"
	"openlist-strm/internal/config"
)

// Stats 是一次任务运行的统计结果。
type Stats struct {
	Scanned         int `json:"scanned"`          // 扫描到的视频文件数
	Created         int `json:"created"`          // 新生成/覆盖的 strm 数
	Skipped         int `json:"skipped"`          // 已存在且未覆盖而跳过的 strm 数
	Deleted         int `json:"deleted"`          // 同步删除的本地 strm 数
	Downloaded      int `json:"downloaded"`       // 下载的伴生文件数
	Failed          int `json:"failed"`           // 处理失败的文件数
	BaselineSkipped int `json:"baseline_skipped"` // only_new 任务被基线过滤跳过的文件数
}

// Runner 执行 STRM 生成任务。
type Runner struct {
	client *alist.Client
	hc     *http.Client
}

func New(client *alist.Client) *Runner {
	return &Runner{client: client, hc: &http.Client{Timeout: 10 * time.Minute}}
}

// 跳过扫描的系统文件/目录（键全小写，比较时对文件名做 ToLower）。
var skipNames = map[string]bool{
	"@eadir":    true,
	"thumbs.db": true,
	".ds_store": true,
}

// skipFile 判断是否跳过系统文件/目录（包含系统缩略图目录及 macOS AppleDouble 衍生文件）。
func skipFile(name string) bool {
	return skipNames[strings.ToLower(name)] || strings.HasPrefix(name, "._")
}

// invalidRemoteName 判断远端条目名是否非法（空串、"."、".." 或含路径分隔符），
// 防止 DFS 陷入死循环或构造越界路径。
func invalidRemoteName(name string) bool {
	return name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\")
}

// checkURLPrefix 检查 path_replace 模式的 url_prefix 是否与下载基址匹配。
func checkURLPrefix(baseURL, urlPrefix string) error {
	dlBase := baseURL + "/d"
	if !strings.HasPrefix(urlPrefix, dlBase) && !strings.HasPrefix(dlBase, urlPrefix) {
		return fmt.Errorf("url_prefix %q 与下载基址 %q 不匹配，请检查配置", urlPrefix, dlBase)
	}
	return nil
}

// Run 执行一次全量任务，返回统计，only_new 任务还返回本次扫描到的完整基线条目（"路径:大小"，已排序）。
// baseline 非 nil 时启用 only_new 基线过滤：基线内且本地文件不存在的远端文件直接跳过；
// 基线内但本地已有产物的文件照常处理（计入 generated，保护 sync_delete 不误删）。
// ctx 取消时尽快退出。
func (r *Runner) Run(ctx context.Context, task config.TaskConfig, baseline []string, log *slog.Logger) (*Stats, []string, error) {
	stats := &Stats{}

	// path_replace / alist_url 模式与伴生文件下载都需要用户 base_path 来拼下载地址。
	basePath := ""
	if task.Mode == config.ModeAlistURL || task.Mode == config.ModePathReplace || task.Download.Enable {
		bp, err := r.client.Me(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("获取用户信息失败: %w", err)
		}
		basePath = bp
	}

	if err := os.MkdirAll(task.TargetDir, 0o755); err != nil {
		return nil, nil, fmt.Errorf("创建目标目录失败: %w", err)
	}

	exts := map[string]bool{}
	for _, e := range task.Exts() {
		exts[e] = true
	}
	downloadExts := task.DownloadExts()

	// only_new 基线集合；nil 表示不过滤。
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
	// 本次扫描生成的全部 strm 的本地绝对路径，用于同步删除。
	generated := map[string]bool{}
	// 与 strm 生成相关的失败数（列目录失败、生成失败；不含伴生下载失败）。
	// 非零时跳过同步删除，防止部分失败被误判为「远端已删除」而误清空本地。
	var scanFailed int
	// 远端实际发现的视频数，包含被基线过滤的存量；用于同步删除的空扫描护栏。
	var remoteVideos int
	// 本次扫描到的全部受管文件条目（"路径:大小"），仅供 only_new 任务更新基线。
	entries := make([]string, 0)

	// path_replace 的 url_prefix 若与下载基址（{base_url}/d）没有任何前缀关系，
	// 则每个文件都必然失败，扫描前直接报错，避免配置错误被放大成逐文件失败。
	if task.Mode == config.ModePathReplace {
		if err := checkURLPrefix(r.client.BaseURL(), task.URLPrefix); err != nil {
			return nil, nil, err
		}
	}

	// 显式栈 DFS 遍历目录，避免深递归。
	stack := []string{task.SourceDir}
scan:
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			wg.Wait()
			return stats, nil, err
		}
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		// refresh=true：手动/cron 触发的全量运行必须看到上游最新状态，
		// 否则 OpenList 缓存未过期时新增文件扫不出来（only_new 任务尤其致命，
		// 它要处理的正是基线之后新增的文件）。
		items, err := r.client.List(ctx, dir, true)
		if err != nil {
			log.Warn("列目录失败，跳过", "dir", dir, "err", err)
			mu.Lock()
			stats.Failed++
			scanFailed++
			mu.Unlock()
			continue
		}
		for _, it := range items {
			if err := ctx.Err(); err != nil {
				break
			}
			if invalidRemoteName(it.Name) {
				log.Warn("跳过非法远端文件名", "dir", dir, "name", it.Name)
				continue
			}
			if skipFile(it.Name) {
				continue
			}
			full := joinPath(dir, it.Name)
			if it.IsDir {
				stack = append(stack, full)
				continue
			}
			ext := strings.ToLower(path.Ext(it.Name))
			if !exts[ext] {
				// 非视频文件：按需作为伴生文件下载。
				if downloadExts[ext] {
					entry := ""
					if task.OnlyNew || baselineSet != nil {
						entry = fmt.Sprintf("%s:%d", full, it.Size)
					}
					if task.OnlyNew {
						entries = append(entries, entry)
					}
					// only_new：基线内且本地不存在的伴生文件不下载。
					if baselineSet != nil && baselineSet[entry] {
						if local, err := relLocalPath(task, full); err != nil || !fileExists(local) {
							mu.Lock()
							stats.BaselineSkipped++
							mu.Unlock()
							continue
						}
					}
					wg.Add(1)
					select {
					case dlSem <- struct{}{}:
					case <-ctx.Done():
						// 未取得信号量且已调用 wg.Done()，必须整体退出扫描：
						// 若继续启动 worker，其退出时会消费他人令牌或永久阻塞在释放信号量处。
						wg.Done()
						break scan
					}
					go func(item alist.FsItem, remotePath string) {
						defer wg.Done()
						defer func() { <-dlSem }()
						downloaded, err := r.downloadOne(ctx, task, basePath, item, remotePath, log)
						mu.Lock()
						defer mu.Unlock()
						switch {
						case err != nil:
							stats.Failed++
							log.Warn("下载伴生文件失败", "path", remotePath, "err", err)
						case downloaded:
							stats.Downloaded++
						}
					}(it, full)
				}
				continue
			}
			remoteVideos++
			entry := ""
			if task.OnlyNew || baselineSet != nil {
				entry = fmt.Sprintf("%s:%d", full, it.Size)
			}
			if task.OnlyNew {
				entries = append(entries, entry)
			}
			// only_new：基线内且本地 strm 不存在的存量文件跳过；
			// 本地已有 strm 的照常处理（计入 generated，防止 sync_delete 误删）。
			if baselineSet != nil && baselineSet[entry] {
				if local, err := localStrmPath(task, full); err != nil || !fileExists(local) {
					mu.Lock()
					stats.BaselineSkipped++
					mu.Unlock()
					continue
				}
			}
			mu.Lock()
			stats.Scanned++
			mu.Unlock()

			wg.Add(1)
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				// 同上：取消分支不得继续启动 worker。
				wg.Done()
				break scan
			}
			go func(item alist.FsItem, remotePath string) {
				defer wg.Done()
				defer func() { <-sem }()
				local, ok, err := r.processOne(ctx, task, basePath, item, remotePath, log)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err != nil:
					stats.Failed++
					scanFailed++
					log.Warn("生成 strm 失败", "path", remotePath, "err", err)
				case ok:
					stats.Created++
					generated[local] = true
				default:
					stats.Skipped++
					generated[local] = true
				}
			}(it, full)
		}
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return stats, nil, err
	}

	// 存在任何与生成相关的失败（列目录失败/文件处理失败）或远端无视频时跳过同步删除：
	// 失败文件不在 generated 集合中，照旧删除会把「远端仍存在」的本地 strm 误清掉；
	// 远端 0 视频时跳过可防止 OpenList 异常导致误清空。
	if task.SyncDelete {
		switch {
		case scanFailed > 0:
			log.Warn("本次运行存在失败项，已跳过同步删除以保护数据", "failed", scanFailed)
		case remoteVideos == 0:
			log.Warn("本次扫描到 0 个视频文件，已跳过同步删除以保护数据")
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
func (r *Runner) processOne(ctx context.Context, task config.TaskConfig, basePath string, item alist.FsItem, remotePath string, log *slog.Logger) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	local, err := localStrmPath(task, remotePath)
	if err != nil {
		return "", false, err
	}

	if !task.Overwrite {
		if _, err := os.Stat(local); err == nil {
			return local, false, nil
		}
	}

	content, err := r.strmContent(task, basePath, item, remotePath)
	if err != nil {
		return local, false, err
	}

	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return local, false, err
	}
	// 原子写：先写临时文件再改名，避免进程中断留下截断的 strm 被 overwrite=false 永久跳过。
	if err := writeFileAtomic(local, []byte(content), 0o644); err != nil {
		return local, false, err
	}
	log.Debug("生成 strm", "local", local, "content", stripQuery(content))
	return local, true, nil
}

// strmContent 按模式计算 .strm 文件内容。
func (r *Runner) strmContent(task config.TaskConfig, basePath string, item alist.FsItem, remotePath string) (string, error) {
	switch task.Mode {
	case config.ModeAlistPath:
		return remotePath, nil
	case config.ModeAlistURL:
		u := r.downloadURL(basePath, item, remotePath, true, true)
		// 配置了 public_url 时，把直链域名替换为公网地址（签名与路径绑定，换域名仍有效）。
		if task.PublicURL != "" {
			u = strings.Replace(u, r.client.BaseURL(), task.PublicURL, 1)
		}
		return u, nil
	case config.ModePathReplace:
		raw := r.downloadURL(basePath, item, remotePath, task.WithSign, task.EncodeEnabled())
		if !strings.HasPrefix(raw, task.URLPrefix) {
			return "", fmt.Errorf("URL %q 不包含前缀 %q", stripQuery(raw), task.URLPrefix)
		}
		return task.PrefixTo + strings.TrimPrefix(raw, task.URLPrefix), nil
	}
	return "", fmt.Errorf("未知 mode %q", task.Mode)
}

// Snapshot 递归扫描任务源目录，返回全部受管文件（视频 + 伴生）的
// 排序 "路径:大小" 条目列表与扫描到的视频文件数，作为 only_new 任务的基线。
// 使用 refresh 绕过服务端缓存。
func (r *Runner) Snapshot(ctx context.Context, task config.TaskConfig) ([]string, int, error) {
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
	stack := []string{task.SourceDir}
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		items, err := r.client.List(ctx, dir, true)
		if err != nil {
			return nil, 0, fmt.Errorf("列目录 %s 失败: %w", dir, err)
		}
		for _, it := range items {
			if err := ctx.Err(); err != nil {
				// 取消必须返回错误而非部分快照：调用方会把成功结果当作基线落盘。
				return nil, 0, err
			}
			if invalidRemoteName(it.Name) || skipFile(it.Name) {
				continue
			}
			full := joinPath(dir, it.Name)
			if it.IsDir {
				stack = append(stack, full)
				continue
			}
			ext := strings.ToLower(path.Ext(it.Name))
			if exts[ext] {
				entries = append(entries, fmt.Sprintf("%s:%d", full, it.Size))
				if videoExts[ext] {
					videoCount++
				}
			}
		}
	}
	sort.Strings(entries)
	return entries, videoCount, nil
}

// downloadOne 下载伴生文件到目标目录同名位置。返回是否真正写入。
func (r *Runner) downloadOne(ctx context.Context, task config.TaskConfig, basePath string, item alist.FsItem, remotePath string, log *slog.Logger) (bool, error) {
	local, err := relLocalPath(task, remotePath)
	if err != nil {
		return false, err
	}

	if !task.Overwrite {
		if fi, err := os.Stat(local); err == nil && fi.Size() == item.Size {
			return false, nil
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		r.downloadURL(basePath, item, remotePath, true, true), nil)
	if err != nil {
		return false, sanitizeURLError(err)
	}
	// 网盘（如 115）的下载签名与 UA 绑定，取链与跳转后的下载必须带一致的 UA，
	// 且 Go 默认 UA 会被 115 拒绝，必须使用配置的用户代理。
	if ua := r.client.UserAgent(); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := r.hc.Do(req)
	if err != nil {
		return false, sanitizeURLError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		return false, err
	}
	// 写唯一临时文件成功后再改名，失败不留半截文件；限制最大 512MB 防异常响应写爆磁盘。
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
	n, err := io.Copy(f, io.LimitReader(resp.Body, 512<<20))
	if err == nil {
		expectedSize := item.Size
		if expectedSize <= 0 && resp.ContentLength > 0 {
			expectedSize = resp.ContentLength
		}
		switch {
		case expectedSize > 0 && n != expectedSize:
			err = fmt.Errorf("下载大小不符: 期望 %d 字节，实际 %d 字节", expectedSize, n)
		case expectedSize <= 0 && n == 512<<20:
			// 远端未提供大小时无法校验完整性，达到上限即视为被截断
			err = fmt.Errorf("远端未提供文件大小且下载达到 512MB 上限，文件可能被截断")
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

// downloadURL 拼接 {base_url}/d{base_path}{full_path}，withSign 时附加签名参数，
// encode 为 false 时路径不做 URL 编码（用于生成明文 Linux 路径）。
func (r *Runner) downloadURL(basePath string, item alist.FsItem, remotePath string, withSign, encode bool) string {
	abs := strings.TrimRight(basePath, "/") + ensureSlash(remotePath)
	if encode {
		abs = encodePath(abs)
	}
	u := r.client.BaseURL() + "/d" + abs
	if withSign && item.Sign != "" {
		u += "?sign=" + url.QueryEscape(item.Sign)
	}
	return u
}

// encodePath 按段 URL 编码路径，保留 "/" 分隔符。
func encodePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// isPathTraversal 判断 filepath.Rel 算出的相对路径是否越出根目录。
// 精确匹配 ".." 或 "../" 前缀，避免误伤 "..foo" 之类的合法文件名。
func isPathTraversal(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// relLocalPath 计算远端文件在目标目录下的本地路径（与远端相对结构一致）。
func relLocalPath(task config.TaskConfig, remotePath string) (string, error) {
	rel, err := filepath.Rel(filepath.FromSlash(task.SourceDir), filepath.FromSlash(remotePath))
	if err != nil || isPathTraversal(rel) {
		return "", fmt.Errorf("非法相对路径 %q", remotePath)
	}
	return filepath.Join(task.TargetDir, rel), nil
}

// localStrmPath 计算远端视频文件对应的本地 .strm 路径。
func localStrmPath(task config.TaskConfig, remotePath string) (string, error) {
	local, err := relLocalPath(task, remotePath)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(local, filepath.Ext(local)) + ".strm", nil
}

// fileExists 判断本地文件是否存在。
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

// sanitizeURLError 去除 *url.Error 中 URL 的查询串（如 ?sign=），防止签名进入日志。
func sanitizeURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return &url.Error{Op: ue.Op, URL: stripQuery(ue.URL), Err: ue.Err}
	}
	return err
}

// stripQuery 去掉 URL 查询串（含 ?sign= 临时签名），避免签名进入日志。
func stripQuery(s string) string {
	if i := strings.IndexByte(s, '?'); i >= 0 {
		return s[:i] + "?..."
	}
	return s
}

func joinPath(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return strings.TrimRight(dir, "/") + "/" + name
}

func ensureSlash(p string) string {
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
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
	// 深目录先删。
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Remove(dirs[i]); err == nil {
			log.Debug("清理空目录", "dir", dirs[i])
		}
	}
}
