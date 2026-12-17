package source

import (
	"errors"
	"syscall"
)

// isStaleMountError 判断错误是否属于网络挂载断联/失效类错误。
// 仅在类 Unix 平台可用；Linux 上覆盖 ESTALE / ENOTCONN / EIO / ETIMEDOUT。
func isStaleMountError(err error) bool {
	return errors.Is(err, syscall.ESTALE) ||
		errors.Is(err, syscall.ENOTCONN) ||
		errors.Is(err, syscall.EIO) ||
		errors.Is(err, syscall.ETIMEDOUT)
}
