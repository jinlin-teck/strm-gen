//go:build linux

package source

import (
	"errors"
	"fmt"
	"path/filepath"
	"syscall"
	"testing"
)

func TestIsStaleMountError(t *testing.T) {
	for _, err := range []error{
		syscall.ESTALE,
		syscall.ENOTCONN,
		syscall.EIO,
		syscall.ETIMEDOUT,
		fmt.Errorf("wrapped: %w", syscall.ESTALE),
	} {
		if !isStaleMountError(err) {
			t.Fatalf("%v 应判定为挂载失效", err)
		}
	}
	if isStaleMountError(errors.New("other")) {
		t.Fatal("普通错误不应判定为挂载失效")
	}
	if isStaleMountError(syscall.ENOENT) {
		t.Fatal("ENOENT 不应判定为挂载失效")
	}
	// 本地文件系统不按网络挂载失效处理，避免把磁盘 EIO 误报为断联
	if IsRemoteStaleError(false, syscall.EIO) {
		t.Fatal("本地文件系统不应判定为挂载失效")
	}
	if !IsRemoteStaleError(true, syscall.ESTALE) {
		t.Fatal("远程挂载的 ESTALE 应判定为挂载失效")
	}
}

func TestDetectMountInfoProbeError(t *testing.T) {
	info := DetectMountInfo(filepath.Join(t.TempDir(), "missing"))
	if info.Err == nil {
		t.Fatal("不存在的路径应保留 statfs 探测错误")
	}
	if info.Kind != MountUnknown {
		t.Fatalf("探测失败应归类为未知文件系统，实际 %s", info.Kind)
	}
	if info.Remote {
		t.Fatalf("非失效类探测错误不应标记为远程挂载: %+v", info)
	}
}
