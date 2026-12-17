//go:build !linux

package source

// isStaleMountError 在非 Linux 平台无法可靠获取网络挂载断联错误码，统一返回 false。
func isStaleMountError(_ error) bool { return false }
