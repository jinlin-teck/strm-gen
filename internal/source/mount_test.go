//go:build !windows

package source

import (
	"testing"
)

func TestClassifyFSMagic(t *testing.T) {
	cases := []struct {
		magic  uint64
		kind   MountKind
		remote bool
	}{
		{fsMagicExt4, MountLocal, false},
		{fsMagicXFS, MountLocal, false},
		{fsMagicOver, MountLocal, false},
		{fsMagicNFS, MountNFS, true},
		{fsMagicSMB2, MountCIFS, true},
		{fsMagicCIFS, MountCIFS, true},
		{fsMagicFUSE, MountFUSE, true},
		{fsMagic9P, Mount9P, true},
		{0x12345678, MountUnknown, true}, // 未知类型保守按远程处理
	}
	for _, c := range cases {
		got := classifyFSMagic(c.magic)
		if got.Kind != c.kind || got.Remote != c.remote || got.Magic != c.magic {
			t.Errorf("magic 0x%x: got %+v, want kind=%s remote=%v", c.magic, got, c.kind, c.remote)
		}
	}
}

func TestDetectMountInfoOnTempDir(t *testing.T) {
	info := DetectMountInfo(t.TempDir())
	// 只校验返回值自洽性，避免测试依赖运行环境的 TMPDIR 所在文件系统。
	if info.Kind == MountLocal && info.Remote {
		t.Fatalf("本地文件系统不应标记为远程: %+v", info)
	}
	if info.Kind == MountUnknown && !info.Remote {
		t.Fatalf("未知文件系统应保守按远程处理: %+v", info)
	}
}
