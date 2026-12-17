//go:build !linux

package source

// statfsType 在非 Linux 平台不可用，返回 0 表示无法识别。
func statfsType(_ string) (uint64, error) { return 0, nil }
