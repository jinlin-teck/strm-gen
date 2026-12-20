package source

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"strm-gen/internal/alist"
	"strm-gen/internal/config"
)

func encodeUTF16(s string, bigEndian, withBOM bool) []byte {
	u16 := utf16.Encode([]rune(s))
	out := make([]byte, 0, len(u16)*2+2)
	if withBOM {
		if bigEndian {
			out = append(out, 0xFE, 0xFF)
		} else {
			out = append(out, 0xFF, 0xFE)
		}
	}
	var buf [2]byte
	for _, v := range u16 {
		if bigEndian {
			binary.BigEndian.PutUint16(buf[:], v)
		} else {
			binary.LittleEndian.PutUint16(buf[:], v)
		}
		out = append(out, buf[:]...)
	}
	return out
}

func TestTree115EncodingsAndFormats(t *testing.T) {
	sample115 := strings.Join([]string{
		"|——media",
		"| |——电影",
		"| | |——奥本海默 (2023)",
		"| | | |——Oppenheimer #1 [4K].mkv",
		"| | | |——Oppenheimer #1 [4K].ass",
		"| | | |——-special-name.mp4",
		"| | | |——emoji_🎬_test.mkv",
		"| | |——空目录",
		"| | |——@eaDir",
		"| | | |——ignored.mp4",
		"| |——剧集",
		"| | |——Show.mkv",
	}, "\n")

	sampleUnicode := strings.Join([]string{
		"media",
		"├── 电影",
		"│   ├── 奥本海默 (2023)",
		"│   │   ├── Oppenheimer #1 [4K].mkv",
		"│   │   └── -special-name.mp4",
		"└── 剧集",
		"    └── Show.mkv",
	}, "\n")

	cases := []struct {
		name  string
		bytes []byte
		want  []string
	}{
		{
			name:  "UTF-16LE BOM",
			bytes: encodeUTF16(sample115, false, true),
			want: []string{
				"奥本海默 (2023)/Oppenheimer #1 [4K].mkv",
				"奥本海默 (2023)/Oppenheimer #1 [4K].ass",
				"奥本海默 (2023)/-special-name.mp4",
				"奥本海默 (2023)/emoji_🎬_test.mkv",
			},
		},
		{
			name:  "UTF-16BE BOM",
			bytes: encodeUTF16(sample115, true, true),
			want: []string{
				"奥本海默 (2023)/Oppenheimer #1 [4K].mkv",
				"奥本海默 (2023)/Oppenheimer #1 [4K].ass",
				"奥本海默 (2023)/-special-name.mp4",
				"奥本海默 (2023)/emoji_🎬_test.mkv",
			},
		},
		{
			name:  "UTF-8 BOM",
			bytes: append([]byte{0xEF, 0xBB, 0xBF}, []byte(sample115)...),
			want: []string{
				"奥本海默 (2023)/Oppenheimer #1 [4K].mkv",
				"奥本海默 (2023)/Oppenheimer #1 [4K].ass",
				"奥本海默 (2023)/-special-name.mp4",
				"奥本海默 (2023)/emoji_🎬_test.mkv",
			},
		},
		{
			name:  "Unicode tree 无 BOM",
			bytes: []byte(sampleUnicode),
			want: []string{
				"奥本海默 (2023)/Oppenheimer #1 [4K].mkv",
				"奥本海默 (2023)/-special-name.mp4",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			treePath := filepath.Join(t.TempDir(), "tree.txt")
			if err := os.WriteFile(treePath, tc.bytes, 0o644); err != nil {
				t.Fatal(err)
			}
			src := NewTree115Source(
				nil,
				&http.Client{},
				config.TaskConfig{
					SourceType: config.SourceTree115,
					TreeFile:   treePath,
					SourceDir:  "/media/电影",
					Mode:       config.ModePathReplace,
					PrefixTo:   "/mnt/115/media/电影",
				},
			)
			if err := src.HealthCheck(context.Background()); err != nil {
				t.Fatalf("HealthCheck 失败: %v", err)
			}
			var got []string
			failed, err := src.Walk(context.Background(), func(it MediaItem) error {
				if it.Size != -1 {
					t.Fatalf("目录树条目 Size 应为 -1，实际 %d", it.Size)
				}
				if filepath.Ext(it.Name) != "" {
					got = append(got, it.RelPath)
				}
				return nil
			})
			if err != nil || failed != 0 {
				t.Fatalf("Walk 失败: failed=%d err=%v", failed, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got=%v, want=%v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("item[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestTree115TruncatedUTF16Rejected(t *testing.T) {
	raw := encodeUTF16("|——media\n| |——a.mkv", false, true)
	raw = raw[:len(raw)-1]
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"奇数截断字节", raw},
		{"孤立高代理项", append(encodeUTF16("|——media\n| |——a", false, true), 0x3D, 0xD8)},
		{"孤立低代理项", append(encodeUTF16("|——media\n| |——a", false, true), 0x00, 0xDC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "bad.txt")
			if err := os.WriteFile(p, tc.data, 0o644); err != nil {
				t.Fatal(err)
			}
			src := NewTree115Source(nil, &http.Client{}, config.TaskConfig{
				SourceType: config.SourceTree115,
				TreeFile:   p,
				SourceDir:  "/",
				Mode:       config.ModeRawPath,
			})
			if _, err := src.Walk(context.Background(), func(MediaItem) error { return nil }); err == nil {
				t.Fatalf("损坏的 UTF-16 文件（%s）应返回错误", tc.name)
			}
		})
	}
}

func TestTree115GlobPicksLatestNonEmpty(t *testing.T) {
	dir := t.TempDir()
	oldFile := filepath.Join(dir, "根目录20260101_目录树.txt")
	newFile := filepath.Join(dir, "根目录20260201_目录树.txt")
	emptyNewest := filepath.Join(dir, "根目录20260301_目录树.txt")
	for _, f := range []string{oldFile, newFile} {
		if err := os.WriteFile(f, []byte("|——media\n| |——a.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(emptyNewest, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_ = os.Chtimes(oldFile, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(newFile, now.Add(-1*time.Hour), now.Add(-1*time.Hour))
	_ = os.Chtimes(emptyNewest, now, now)
	checksum := newFile + ".sha256"
	if err := os.WriteFile(checksum, []byte("校验文件"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(checksum, now, now)

	resolved, _, err := ResolveTreeFile(filepath.Join(dir, "根目录*"))
	if err != nil {
		t.Fatalf("ResolveTreeFile 失败: %v", err)
	}
	if resolved != newFile {
		t.Fatalf("期望选中最新非空文件 %q，实际 %q", newFile, resolved)
	}
}

func TestTree115HTTPTreeSourceAndAuthAndSignDetection(t *testing.T) {
	treeBody := []byte("|——media\n| |——电影\n| | |——A #1.mkv\n")
	treeSum := fmt.Sprintf("%x  tree.txt\n", sha256.Sum256(treeBody))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/tree.txt":
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", fmt.Sprint(len(treeBody)))
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write(treeBody)
		case "/open/tree.txt.sha256":
			_, _ = w.Write([]byte(treeSum))
		case "/auth/tree.txt":
			u, p, ok := r.BasicAuth()
			if !ok || u != "reader" || p != "pass123" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed) // 验证 405 时允许回退 GET
				return
			}
			_, _ = w.Write(treeBody)
		case "/bearer/tree.txt":
			if r.Header.Get("Authorization") != "Bearer tok-xyz" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = w.Write(treeBody)
		case "/openlist-signed/tree.txt":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{"code":401,"message":"sign is required"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1) 免鉴权 HTTP 目录树 + .sha256 校验通过
	srcOpen := NewTree115Source(nil, srv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		TreeFile:   srv.URL + "/open/tree.txt",
		SourceDir:  "/media/电影",
		Mode:       config.ModeRawPath,
		SyncDelete: true,
	})
	var items []MediaItem
	if _, err := srcOpen.Walk(context.Background(), func(it MediaItem) error {
		items = append(items, it)
		return nil
	}); err != nil {
		t.Fatalf("免鉴权 HTTP 目录树 Walk 失败: %v", err)
	}
	if len(items) != 1 || items[0].RelPath != "A #1.mkv" {
		t.Fatalf("HTTP 目录树解析异常: %+v", items)
	}
	if err := srcOpen.CheckSyncDelete(); err != nil {
		t.Fatalf("匹配的 HTTP .sha256 应允许 sync_delete: %v", err)
	}

	// 2) Basic Auth 鉴权（含 HEAD 返回 405 自动放行 GET）
	srcBasic := NewTree115Source(nil, srv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		TreeFile:   srv.URL + "/auth/tree.txt",
		HTTPAuth:   &config.HTTPAuthConfig{Username: "reader", Password: "pass123"},
		SourceDir:  "/media/电影",
		Mode:       config.ModeRawPath,
	})
	if _, err := srcBasic.Walk(context.Background(), func(MediaItem) error { return nil }); err != nil {
		t.Fatalf("Basic Auth HTTP 目录树失败: %v", err)
	}

	// 3) 缺少鉴权返回 401 时给出签名/鉴权中文提示
	srcNoAuth := NewTree115Source(nil, srv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		TreeFile:   srv.URL + "/auth/tree.txt",
		SourceDir:  "/media/电影",
		Mode:       config.ModeRawPath,
	})
	if err := srcNoAuth.HealthCheck(context.Background()); err == nil || !strings.Contains(err.Error(), "签名") {
		t.Fatalf("401 时应返回含签名/鉴权提示的错误，实际: %v", err)
	}

	// 4) 自定义 Authorization Header（Bearer）
	srcBearer := NewTree115Source(nil, srv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		TreeFile:   srv.URL + "/bearer/tree.txt",
		HTTPAuth:   &config.HTTPAuthConfig{Header: "Bearer tok-xyz"},
		SourceDir:  "/media/电影",
		Mode:       config.ModeRawPath,
	})
	if _, err := srcBearer.Walk(context.Background(), func(MediaItem) error { return nil }); err != nil {
		t.Fatalf("Bearer HTTP 目录树失败: %v", err)
	}

	// 5) OpenList 返回 JSON 错误体时拦截而非当目录树静默解析
	srcJSONErr := NewTree115Source(nil, srv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		TreeFile:   srv.URL + "/openlist-signed/tree.txt",
		SourceDir:  "/media/电影",
		Mode:       config.ModeRawPath,
	})
	if _, err := srcJSONErr.Walk(context.Background(), func(MediaItem) error { return nil }); err == nil || !strings.Contains(err.Error(), "sign is required") {
		t.Fatalf("应识别 OpenList JSON 签名报错，实际: %v", err)
	}
}

func TestTree115OpenListSchemeGlobAndSignedDownload(t *testing.T) {
	newTree := []byte("|——media\n| |——电影\n| | |——NewMovie.mkv\n")
	newSum := fmt.Sprintf("%x  根目录20260201_目录树.txt\n", sha256.Sum256(newTree))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/me":
			if r.Header.Get("Authorization") != "ol-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"base_path": "/root"}})
		case "/api/fs/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{
					"content": []map[string]any{
						{"name": "根目录20260101_目录树.txt", "size": 100, "is_dir": false, "sign": "s-old", "modified": "2026-01-01T00:00:00Z"},
						{"name": "根目录20260201_目录树.txt", "size": len(newTree), "is_dir": false, "sign": "s-new", "modified": "2026-02-01T00:00:00Z"},
						{"name": "根目录20260201_目录树.txt.sha256", "size": len(newSum), "is_dir": false, "sign": "s-sum", "modified": "2026-02-01T00:00:01Z"},
					},
				},
			})
		case "/d/root/115/目录树/根目录20260201_目录树.txt":
			if r.URL.Query().Get("sign") != "s-new" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write(newTree)
		case "/d/root/115/目录树/根目录20260201_目录树.txt.sha256":
			if r.URL.Query().Get("sign") != "s-sum" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(newSum))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := alist.New(srv.URL, "ol-tok", 0, config.DefaultUserAgent)
	task := config.TaskConfig{
		SourceType: config.SourceTree115,
		TreeFile:   "openlist:///115/目录树/根目录*_目录树.txt",
		SourceDir:  "/media/电影",
		Mode:       config.ModeRawPath,
		SyncDelete: true,
	}
	src := NewTree115Source(client, srv.Client(), task)
	var got []string
	if _, err := src.Walk(context.Background(), func(it MediaItem) error {
		got = append(got, it.RelPath)
		return nil
	}); err != nil {
		t.Fatalf("openlist:// 目录树扫描失败: %v", err)
	}
	if len(got) != 1 || got[0] != "NewMovie.mkv" {
		t.Fatalf("期望命中最新目录树条目 NewMovie.mkv，实际: %v", got)
	}
	if err := src.CheckSyncDelete(); err != nil {
		t.Fatalf("openlist:// 同目录 .sha256 校验应通过: %v", err)
	}

	probe, err := ProbeTreeFile(context.Background(), client, srv.Client(), task)
	if err != nil || probe.SourceKind != "openlist" || probe.Entries != 1 {
		t.Fatalf("ProbeTreeFile 异常: %+v err=%v", probe, err)
	}
}

func TestTree115StrmContentAndCompanion(t *testing.T) {
	var hits atomic.Int32
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotAuth = r.Header.Get("Authorization")
		if r.URL.RawPath != "" && strings.Contains(r.URL.RawPath, "#") {
			t.Errorf("URL 未正确编码 #: %s", r.URL.RawPath)
		}
		_, _ = w.Write([]byte("sub-content"))
	}))
	defer srv.Close()

	// 1) http_url 输出编码 + 伴生文件带任务级 HTTPAuth 下载
	yes := true
	srcHTTP := NewTree115Source(
		nil,
		srv.Client(),
		config.TaskConfig{
			SourceType: config.SourceTree115,
			SourceDir:  "/media/电影",
			Mode:       config.ModeHTTPURL,
			PublicURL:  srv.URL + "/dav/115/电影",
			URLEncode:  &yes,
			HTTPAuth:   &config.HTTPAuthConfig{Username: "u1", Password: "p@1"},
		},
	)
	content, err := srcHTTP.StrmContent(context.Background(), MediaItem{
		RelPath: "测试 2024/A #1?.mkv",
		FullID:  "/media/电影/测试 2024/A #1?.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(content, "/dav/115/%E7%94%B5%E5%BD%B1/%E6%B5%8B%E8%AF%95%202024/A%20%231%3F.mkv") {
		t.Fatalf("http_url 应对 public_url 与相对路径统一 URL 编码，实际: %s", content)
	}
	// 已编码的 public_url 不应被双重编码
	srcEncodedPub := NewTree115Source(nil, srv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		SourceDir:  "/media/电影",
		Mode:       config.ModeHTTPURL,
		PublicURL:  srv.URL + "/dav/115/%E7%94%B5%E5%BD%B1",
		URLEncode:  &yes,
	})
	encContent, err := srcEncodedPub.StrmContent(context.Background(), MediaItem{
		RelPath: "测试 2024/A #1?.mkv",
		FullID:  "/media/电影/测试 2024/A #1?.mkv",
	})
	if err != nil || encContent != content {
		t.Fatalf("已编码 public_url 不应双重编码: got=%q want=%q err=%v", encContent, content, err)
	}
	// path_replace 输出为 HTTP 链接时，prefix_to 中的空格/中文也应按段编码
	srcReplaceHTTP := NewTree115Source(nil, srv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		SourceDir:  "/media/电影",
		Mode:       config.ModePathReplace,
		PrefixTo:   srv.URL + "/dav/My 电影",
	})
	replaceHTTPOut, err := srcReplaceHTTP.StrmContent(context.Background(), MediaItem{
		RelPath: "A #1.mkv",
		FullID:  "/media/电影/A #1.mkv",
	})
	if err != nil || !strings.HasSuffix(replaceHTTPOut, "/dav/My%20%E7%94%B5%E5%BD%B1/A%20%231.mkv") {
		t.Fatalf("path_replace HTTP prefix_to 编码异常: %q err=%v", replaceHTTPOut, err)
	}

	rc, size, err := srcHTTP.OpenCompanion(context.Background(), MediaItem{
		RelPath: "测试/sub #1.srt",
		FullID:  "/media/电影/测试/sub #1.srt",
		Name:    "sub #1.srt",
	})
	if err != nil {
		t.Fatalf("HTTP OpenCompanion 失败: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "sub-content" || size != int64(len("sub-content")) || hits.Load() != 1 || !strings.HasPrefix(gotAuth, "Basic ") {
		t.Fatalf("HTTP 伴生下载不符合预期: data=%q size=%d hits=%d auth=%q", data, size, hits.Load(), gotAuth)
	}

	// 2) raw_path 原样输出树内路径
	srcRaw := NewTree115Source(nil, srv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		SourceDir:  "/media/电影",
		Mode:       config.ModeRawPath,
	})
	rawOut, err := srcRaw.StrmContent(context.Background(), MediaItem{
		RelPath: "奥本海默 (2023)/A #1.mkv",
		FullID:  "/media/电影/奥本海默 (2023)/A #1.mkv",
	})
	if err != nil || rawOut != "/media/电影/奥本海默 (2023)/A #1.mkv" {
		t.Fatalf("raw_path 输出异常: %q err=%v", rawOut, err)
	}

	// 3) path_replace 替换为本地挂载路径（默认不编码），且支持本地读取伴生与防符号链接越界
	mountRoot := t.TempDir()
	localSub := filepath.Join(mountRoot, "测试", "sub.srt")
	_ = os.MkdirAll(filepath.Dir(localSub), 0o755)
	_ = os.WriteFile(localSub, []byte("local-sub"), 0o644)

	srcMount := NewTree115Source(nil, srv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		SourceDir:  "/media/电影",
		Mode:       config.ModePathReplace,
		PrefixTo:   mountRoot,
	})
	mStrm, err := srcMount.StrmContent(context.Background(), MediaItem{
		RelPath: "奥本海默 (2023)/A #1.mkv",
		FullID:  "/media/电影/奥本海默 (2023)/A #1.mkv",
	})
	if err != nil || mStrm != filepath.ToSlash(mountRoot)+"/奥本海默 (2023)/A #1.mkv" {
		t.Fatalf("path_replace 本地输出异常: %q err=%v", mStrm, err)
	}

	rc2, size2, err := srcMount.OpenCompanion(context.Background(), MediaItem{
		RelPath: "测试/sub.srt",
		FullID:  "/media/电影/测试/sub.srt",
		Name:    "sub.srt",
	})
	if err != nil {
		t.Fatalf("path_replace 本地伴生读取失败: %v", err)
	}
	data2, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if string(data2) != "local-sub" || size2 != int64(len("local-sub")) {
		t.Fatalf("本地伴生读取内容异常: %q size=%d", data2, size2)
	}

	outside := filepath.Join(t.TempDir(), "secret.srt")
	_ = os.WriteFile(outside, []byte("secret"), 0o644)
	escapeLink := filepath.Join(mountRoot, "escape.srt")
	if err := os.Symlink(outside, escapeLink); err == nil {
		if _, _, err := srcMount.OpenCompanion(context.Background(), MediaItem{
			RelPath: "escape.srt",
			FullID:  "/media/电影/escape.srt",
			Name:    "escape.srt",
		}); err == nil {
			t.Fatal("path_replace 本地根下越界符号链接伴生文件应被 OpenInRoot 阻止")
		}

		// 3.1) path_replace 去除前缀（prefix_to 为空）时仍应约束到映射后的本地子目录，而非退化为根目录 /
		srcStrip := NewTree115Source(nil, srv.Client(), config.TaskConfig{
			SourceType: config.SourceTree115,
			SourceDir:  "/115" + filepath.ToSlash(mountRoot),
			Mode:       config.ModePathReplace,
			URLPrefix:  "/115",
			PrefixTo:   "",
		})
		rcStrip, _, err := srcStrip.OpenCompanion(context.Background(), MediaItem{
			RelPath: "测试/sub.srt",
			FullID:  "/115" + filepath.ToSlash(mountRoot) + "/测试/sub.srt",
			Name:    "sub.srt",
		})
		if err != nil {
			t.Fatalf("path_replace 空 prefix_to 合法伴生文件应可读: %v", err)
		}
		_ = rcStrip.Close()
		if _, _, err := srcStrip.OpenCompanion(context.Background(), MediaItem{
			RelPath: "escape.srt",
			FullID:  "/115" + filepath.ToSlash(mountRoot) + "/escape.srt",
			Name:    "escape.srt",
		}); err == nil {
			t.Fatal("path_replace 空 prefix_to 下越界符号链接应被 OpenInRoot 阻止，不得退化为根目录 /")
		}
	}

	// 3.2) 映射结果为系统根目录 / 时应直接拒绝本地伴生读取
	srcRootReject := NewTree115Source(nil, srv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		SourceDir:  "/media",
		Mode:       config.ModePathReplace,
		URLPrefix:  "/media",
		PrefixTo:   "",
	})
	if _, _, err := srcRootReject.OpenCompanion(context.Background(), MediaItem{
		RelPath: "etc/hosts",
		FullID:  "/media/etc/hosts",
		Name:    "hosts",
	}); err == nil || !strings.Contains(err.Error(), "根目录") {
		t.Fatalf("系统根目录作为伴生根时应被拒绝，实际: %v", err)
	}
}

func TestTree115CrossOriginRedirectStripsAuthAndChecksumRawPath(t *testing.T) {
	// 1) 同主机不同端口重定向时必须剥离 Authorization 与带签名的 Referer，同时保留 User-Agent；
	//    并且跨源重定向 target 对 HEAD 返回 403（模拟 GET 预签名存储）时，Walk 仍应通过 GET 成功。
	var gotRedirectAuth, gotRedirectUA, gotRedirectReferer string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		gotRedirectAuth = r.Header.Get("Authorization")
		gotRedirectUA = r.Header.Get("User-Agent")
		gotRedirectReferer = r.Header.Get("Referer")
		_, _ = w.Write([]byte("|——media\n| |——a.mkv\n"))
	}))
	defer targetSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tree.txt":
			if r.Header.Get("Authorization") != "Bearer secret-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, targetSrv.URL+"/real-tree.txt", http.StatusFound)
		case "/head-501.txt":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotImplemented)
				return
			}
			_, _ = w.Write([]byte("|——media\n| |——c.mkv\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer originSrv.Close()

	// 1a) 跨端口重定向：剥离 Authorization 与 Referer（含 ?sign=），兼容跨源 HEAD 403
	src := NewTree115Source(nil, originSrv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		TreeFile:   originSrv.URL + "/tree.txt?sign=secret-sign",
		HTTPAuth:   &config.HTTPAuthConfig{Header: "Bearer secret-tok"},
		SourceDir:  "/media",
		Mode:       config.ModeRawPath,
	})
	if _, err := src.Walk(context.Background(), func(MediaItem) error { return nil }); err != nil {
		t.Fatalf("跨端口重定向（含跨源 HEAD 403）Walk 失败: %v", err)
	}
	if gotRedirectAuth != "" {
		t.Fatalf("跨端口重定向不应透传 Authorization，实际收到: %q", gotRedirectAuth)
	}
	if gotRedirectReferer != "" {
		t.Fatalf("跨端口重定向不应透传含签名的 Referer，实际收到: %q", gotRedirectReferer)
	}
	if gotRedirectUA != config.DefaultUserAgent {
		t.Fatalf("重定向应保留 User-Agent，实际: %q", gotRedirectUA)
	}

	// 1b) 4 跳重定向 A -> B -> A -> A 不得重新附带初始 Authorization
	var aURL, aHop4Auth string
	bounceBack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, aURL+"/hop3", http.StatusFound)
	}))
	defer bounceBack.Close()
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hop1":
			if r.Header.Get("Authorization") != "Bearer secret-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, bounceBack.URL+"/hop2", http.StatusFound)
		case "/hop3":
			http.Redirect(w, r, aURL+"/hop4", http.StatusFound)
		case "/hop4":
			aHop4Auth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte("|——media\n| |——d.mkv\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srvA.Close()
	aURL = srvA.URL

	srcBounce := NewTree115Source(nil, srvA.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		TreeFile:   srvA.URL + "/hop1",
		HTTPAuth:   &config.HTTPAuthConfig{Header: "Bearer secret-tok"},
		SourceDir:  "/media",
		Mode:       config.ModeRawPath,
	})
	if _, err := srcBounce.Walk(context.Background(), func(MediaItem) error { return nil }); err != nil {
		t.Fatalf("4 跳重定向 Walk 失败: %v", err)
	}
	if aHop4Auth != "" {
		t.Fatalf("A -> B -> A -> A 4 跳重定向不得重新携带 Authorization，实际: %q", aHop4Auth)
	}

	// 1c) HEAD 返回 501 Not Implemented 时留待 GET 阶段读取
	src501 := NewTree115Source(nil, originSrv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		TreeFile:   originSrv.URL + "/head-501.txt",
		SourceDir:  "/media",
		Mode:       config.ModeRawPath,
	})
	if _, err := src501.Walk(context.Background(), func(MediaItem) error { return nil }); err != nil {
		t.Fatalf("HEAD 返回 501 时应回退 GET 成功，实际: %v", err)
	}

	// 2) buildHTTPChecksumURL 应保留 RawPath 中的转义斜杠 %2F
	csURL, err := buildHTTPChecksumURL("http://192.168.1.10:8090/dir/a%2Fb.txt")
	if err != nil {
		t.Fatalf("buildHTTPChecksumURL 失败: %v", err)
	}
	if csURL != "http://192.168.1.10:8090/dir/a%2Fb.txt.sha256" {
		t.Fatalf("buildHTTPChecksumURL 丢失 RawPath 编码: %q", csURL)
	}
}
