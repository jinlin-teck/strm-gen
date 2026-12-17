package source

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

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
				config.CD2Config{},
				nil,
				&http.Client{},
				config.TaskConfig{
					SourceType: config.SourceTree115,
					TreeFile:   treePath,
					SourceDir:  "/media/电影",
					Mode:       config.ModeMountPath,
					MountRoot:  "/mnt/115/media/电影",
				},
				slog.New(slog.NewTextHandler(io.Discard, nil)),
			)
			if err := src.HealthCheck(context.Background()); err != nil {
				t.Fatalf("HealthCheck 失败: %v", err)
			}
			var got []string
			failed, err := src.Walk(context.Background(), func(it MediaItem) error {
				if it.Size != -1 {
					t.Fatalf("目录树条目 Size 应为 -1，实际 %d", it.Size)
				}
				// 空目录没有文件后缀，实际执行时由 strm.Runner 按视频/伴生后缀过滤；这里只收集媒体/字幕条目。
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
	raw = raw[:len(raw)-1] // 制造奇数截断字节
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"奇数截断字节", raw},
		// 末尾孤立高代理项（0xD83D 无后续低代理项）
		{"孤立高代理项", append(encodeUTF16("|——media\n| |——a", false, true), 0x3D, 0xD8)},
		// 末尾孤立低代理项（0xDC00 的 UTF-16LE 字节序为 0x00, 0xDC）
		{"孤立低代理项", append(encodeUTF16("|——media\n| |——a", false, true), 0x00, 0xDC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "bad.txt")
			if err := os.WriteFile(p, tc.data, 0o644); err != nil {
				t.Fatal(err)
			}
			src := NewTree115Source(config.CD2Config{}, nil, &http.Client{}, config.TaskConfig{
				SourceType: config.SourceTree115,
				TreeFile:   p,
				SourceDir:  "/",
				Mode:       config.ModeMountPath,
				MountRoot:  "/mnt/115",
			}, slog.New(slog.NewTextHandler(io.Discard, nil)))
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

	// 1) cd2_webdav 输出编码、鉴权嵌入与日志脱敏
	yes := true
	src := NewTree115Source(
		config.CD2Config{WebDAVURL: srv.URL + "/dav", Username: "u1", Password: "p@1", WaitTime: 30},
		NewThrottler(30),
		srv.Client(),
		config.TaskConfig{
			SourceType:   config.SourceTree115,
			Mode:         config.ModeCD2WebDAV,
			WebDAVPrefix: "/115/电影",
			EmbedAuth:    true,
			URLEncode:    &yes,
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	content, err := src.StrmContent(context.Background(), MediaItem{
		RelPath: "测试 2024/A #1?.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(content, "u1:p%401@") || !strings.Contains(content, "%231%3F.mkv") {
		t.Fatalf("WebDAV URL 生成异常: %s", content)
	}
	if strings.Contains(SanitizeURLForLog(content), "p%401") {
		t.Fatalf("SanitizeURLForLog 未脱敏密码: %s", SanitizeURLForLog(content))
	}

	// 2) 无 mount_root 时伴生文件走 WebDAV Header Basic Auth + 限速
	rc, size, err := src.OpenCompanion(context.Background(), MediaItem{RelPath: "测试/sub #1.srt"})
	if err != nil {
		t.Fatalf("OpenCompanion 失败: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "sub-content" || size != int64(len("sub-content")) || hits.Load() != 1 || !strings.HasPrefix(gotAuth, "Basic ") {
		t.Fatalf("WebDAV 伴生下载不符合预期: data=%q size=%d hits=%d auth=%q", data, size, hits.Load(), gotAuth)
	}

	// 3) 配置 mount_root 且本地存在时优先走本地读取，不再请求 WebDAV
	mountRoot := t.TempDir()
	localSub := filepath.Join(mountRoot, "测试", "sub.srt")
	_ = os.MkdirAll(filepath.Dir(localSub), 0o755)
	_ = os.WriteFile(localSub, []byte("local-sub"), 0o644)
	srcLocal := NewTree115Source(
		config.CD2Config{WebDAVURL: srv.URL + "/dav"},
		nil,
		srv.Client(),
		config.TaskConfig{
			SourceType:   config.SourceTree115,
			Mode:         config.ModeCD2WebDAV,
			WebDAVPrefix: "/115",
			MountRoot:    mountRoot,
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	rc2, size2, err := srcLocal.OpenCompanion(context.Background(), MediaItem{RelPath: "测试/sub.srt"})
	if err != nil {
		t.Fatalf("本地伴生读取失败: %v", err)
	}
	data2, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if string(data2) != "local-sub" || size2 != int64(len("local-sub")) || hits.Load() != 1 {
		t.Fatalf("应优先走本地读取: data=%q hits=%d", data2, hits.Load())
	}

	// 4) mount_path 模式不编码
	srcMount := NewTree115Source(config.CD2Config{}, nil, srv.Client(), config.TaskConfig{
		SourceType: config.SourceTree115,
		Mode:       config.ModeMountPath,
		MountRoot:  "/mnt/115/电影",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mStrm, err := srcMount.StrmContent(context.Background(), MediaItem{RelPath: "奥本海默 (2023)/A #1.mkv"})
	if err != nil || mStrm != "/mnt/115/电影/奥本海默 (2023)/A #1.mkv" {
		t.Fatalf("mount_path 输出异常: %q err=%v", mStrm, err)
	}

	// 5) public_url 独立模式不发送全局 cd2 Basic Auth；mount_root 软链越界被阻止
	var gotPubAuth string
	pubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPubAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("pub-sub"))
	}))
	defer pubSrv.Close()

	srcPubOnly := NewTree115Source(
		config.CD2Config{Username: "u1", Password: "p1"},
		nil,
		pubSrv.Client(),
		config.TaskConfig{
			SourceType:   config.SourceTree115,
			Mode:         config.ModeCD2WebDAV,
			PublicURL:    pubSrv.URL + "/dav",
			WebDAVPrefix: "/115",
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	rc3, _, err := srcPubOnly.OpenCompanion(context.Background(), MediaItem{RelPath: "a.srt"})
	if err != nil {
		t.Fatal(err)
	}
	_ = rc3.Close()
	if gotPubAuth != "" {
		t.Fatalf("仅配置 public_url 时不应外发全局 cd2 Basic Auth: %q", gotPubAuth)
	}

	outside := filepath.Join(t.TempDir(), "secret.srt")
	_ = os.WriteFile(outside, []byte("secret"), 0o644)
	escapeLink := filepath.Join(mountRoot, "escape.srt")
	if err := os.Symlink(outside, escapeLink); err == nil {
		srcMountGuard := NewTree115Source(config.CD2Config{}, nil, srv.Client(), config.TaskConfig{
			SourceType: config.SourceTree115,
			Mode:       config.ModeMountPath,
			MountRoot:  mountRoot,
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if _, _, err := srcMountGuard.OpenCompanion(context.Background(), MediaItem{RelPath: "escape.srt"}); err == nil {
			t.Fatal("mount_root 下越界符号链接伴生文件应被 OpenInRoot 阻止")
		}
	}
}
