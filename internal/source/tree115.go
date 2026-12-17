package source

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"unicode/utf16"
	"unicode/utf8"

	"strm-gen/internal/config"
)

// maxTreeFileSize 限定目录树文本最大大小（256MB），防止 glob 误匹配超大文件写爆临时目录。
const maxTreeFileSize int64 = 256 << 20

const treeChecksumSuffix = ".sha256"

// Tree115Source 实现数据源 B：解析 115 导出的目录树文本文件并生成挂载路径或 CD2 WebDAV HTTP 链接。
type Tree115Source struct {
	cd2Cfg    config.CD2Config
	task      config.TaskConfig
	hc        *http.Client
	throttler *Throttler
	log       *slog.Logger

	resolvedFile      string
	resolvedInfo      os.FileInfo
	usedFallbackTree  bool
	syncDeleteChecked bool
	syncDeleteErr     error
}

// NewTree115Source 构造 115 目录树数据源。
func NewTree115Source(cd2Cfg config.CD2Config, throttler *Throttler, hc *http.Client, task config.TaskConfig, log *slog.Logger) *Tree115Source {
	return &Tree115Source{
		cd2Cfg:    cd2Cfg,
		task:      task,
		hc:        hc,
		throttler: throttler,
		log:       log,
	}
}

// ResolveTreeFile 根据精确路径或 glob 模式查找最新且非空的目录树文件。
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

// HealthCheck 校验目录树文件存在且非空，防止空文件或未挂载触发 sync_delete。
func (s *Tree115Source) HealthCheck(_ context.Context) error {
	p, fi, fallback, err := resolveTreeFile(s.task.TreeFile)
	if err != nil {
		return err
	}
	s.resolvedFile = p
	s.resolvedInfo = fi
	s.usedFallbackTree = fallback
	return nil
}

// Walk 将目录树先顺序拷贝到本地临时文件再流式解码解析，避免长时间占用 FUSE/CD2 句柄。
func (s *Tree115Source) Walk(ctx context.Context, onItem func(MediaItem) error) (int, error) {
	s.syncDeleteChecked = false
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
	tmpPath, err := copyTreeToTemp(ctx, s.resolvedFile, s.resolvedInfo, checksumWriter)
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.Remove(tmpPath) }()
	if s.task.SyncDelete {
		if s.usedFallbackTree {
			s.syncDeleteErr = fmt.Errorf("无法确认 glob 已选中最新的目录树文件")
		} else {
			s.syncDeleteErr = verifyTreeChecksum(s.resolvedFile+treeChecksumSuffix, hex.EncodeToString(checksum.Sum(nil)))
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

// ProbeTreeFile 使用正式扫描流程检查所选目录树及源前缀。
func ProbeTreeFile(ctx context.Context, pattern, sourceDir string) (string, os.FileInfo, int, error) {
	s := &Tree115Source{task: config.TaskConfig{TreeFile: pattern, SourceDir: sourceDir}}
	count := 0
	_, err := s.Walk(ctx, func(MediaItem) error {
		count++
		return nil
	})
	return s.resolvedFile, s.resolvedInfo, count, err
}

func verifyTreeChecksum(path, digest string) error {
	const maxChecksumFileSize = 8192
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("无法读取目录树校验文件 %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxChecksumFileSize {
		return fmt.Errorf("目录树校验文件 %s 格式不正确", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("无法读取目录树校验文件 %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxChecksumFileSize+1))
	if err != nil {
		return fmt.Errorf("读取目录树校验文件 %s 失败: %w", path, err)
	}
	fields := strings.Fields(string(data))
	if len(data) > maxChecksumFileSize || len(fields) == 0 || !strings.EqualFold(fields[0], digest) {
		return fmt.Errorf("目录树校验文件 %s 与本次扫描内容不匹配", path)
	}
	return nil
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

// StrmContent 按 mount_path 或 cd2_webdav 模式生成 .strm 内容。
func (s *Tree115Source) StrmContent(_ context.Context, item MediaItem) (string, error) {
	switch s.task.Mode {
	case config.ModeMountPath:
		root := strings.TrimRight(filepath.ToSlash(s.task.MountRoot), "/")
		return root + "/" + strings.TrimLeft(item.RelPath, "/"), nil
	case config.ModeCD2WebDAV:
		base := s.task.PublicURL
		if base == "" {
			base = s.cd2Cfg.WebDAVURL
		}
		return buildWebDAVURL(base, s.task.WebDAVPrefix, item.RelPath, s.task.EncodeEnabled(), s.task.EmbedAuth, s.cd2Cfg.Username, s.cd2Cfg.Password)
	}
	return "", fmt.Errorf("tree_115 不支持 mode %q", s.task.Mode)
}

// OpenCompanion 优先从 mount_root 本地读取伴生文件（os.OpenInRoot 防软链越界），
// 未配置或不可读且处于 cd2_webdav 模式时走限速 WebDAV HTTP 拉取。
func (s *Tree115Source) OpenCompanion(ctx context.Context, item MediaItem) (io.ReadCloser, int64, error) {
	if s.task.MountRoot != "" {
		rel := filepath.FromSlash(strings.TrimLeft(item.RelPath, "/"))
		if rel == "" || rel == "." || IsPathTraversal(rel) || filepath.IsAbs(rel) {
			return nil, -1, fmt.Errorf("非法伴生文件路径 %q", item.RelPath)
		}
		f, err := os.OpenInRoot(s.task.MountRoot, rel)
		if err == nil {
			fi, statErr := f.Stat()
			if statErr == nil && !fi.IsDir() {
				return f, fi.Size(), nil
			}
			_ = f.Close()
			return nil, -1, fmt.Errorf("伴生文件本地读取异常 %s", item.RelPath)
		}
		if s.task.Mode == config.ModeMountPath || (s.cd2Cfg.WebDAVURL == "" && s.task.PublicURL == "") {
			return nil, -1, err
		}
		s.log.Debug("mount_root 本地未命中伴生文件，回退 WebDAV 下载", "path", item.RelPath, "err", err)
	}

	if s.task.Mode != config.ModeCD2WebDAV {
		return nil, -1, fmt.Errorf("伴生文件不可用: %s", item.RelPath)
	}
	if err := s.throttler.Wait(ctx); err != nil {
		return nil, -1, err
	}
	base := s.cd2Cfg.WebDAVURL
	sendBasicAuth := s.cd2Cfg.Username != ""
	if base == "" {
		base = s.task.PublicURL
		sendBasicAuth = false
	}
	rawURL, err := buildWebDAVURL(base, s.task.WebDAVPrefix, item.RelPath, true, false, "", "")
	if err != nil {
		return nil, -1, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, -1, SanitizeURLError(err)
	}
	if sendBasicAuth {
		req.SetBasicAuth(s.cd2Cfg.Username, s.cd2Cfg.Password)
	}
	resp, err := s.hc.Do(req)
	if err != nil {
		return nil, -1, SanitizeURLError(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, -1, fmt.Errorf("WebDAV HTTP %d", resp.StatusCode)
	}
	expected := int64(-1)
	if resp.ContentLength > 0 {
		expected = resp.ContentLength
	}
	return resp.Body, expected, nil
}

func buildWebDAVURL(base, prefix, relPath string, encode, embedAuth bool, user, pass string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("WebDAV 基址非法 %q", SanitizeURLForLog(base))
	}
	joined := strings.TrimRight(u.Path, "/") + EnsureSlash(JoinSlash(prefix, relPath))
	if encode {
		joined = EncodePathSegments(joined)
	}
	host := u.Host
	if embedAuth && user != "" {
		host = url.UserPassword(user, pass).String() + "@" + host
	}
	return u.Scheme + "://" + host + joined, nil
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
