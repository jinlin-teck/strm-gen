//go:build linux

package source

import "syscall"

// statfsType 返回路径所在文件系统的 magic 类型编号。
func statfsType(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	// 32 位平台 Statfs_t.Type 为 int32，转 uint32 再扩展避免 magic 符号扩展。
	return uint64(uint32(st.Type)), nil
}
