//go:build windows

package store

import (
	"errors"
	"syscall"
)

// errnoSharingViolation 是 Windows 的 ERROR_SHARING_VIOLATION(32)：
// 文件被他人打开且共享模式冲突。标准库只在 internal 包里定义了它，这里按
// Win32 错误码自行声明（错误码是稳定契约，不会变）。
const errnoSharingViolation = syscall.Errno(32)

// isFileOccupied 判断 rename 失败是否属于「文件被其他句柄短暂持有」：
//   - ERROR_ACCESS_DENIED(5)：目标被无 FILE_SHARE_DELETE 的句柄打开，覆盖被拒；
//   - ERROR_SHARING_VIOLATION(32)：源 / 目标被打开导致共享冲突。
//
// 注意 ERROR_SHARING_VIOLATION 不映射到 fs.ErrPermission（见 syscall 的
// Errno.Is），必须显式判断。这两类错误通常来自杀毒 / 索引器的瞬态扫描，
// 值得有限重试；其他错误不重试。
func isFileOccupied(err error) bool {
	return errors.Is(err, syscall.ERROR_ACCESS_DENIED) || errors.Is(err, errnoSharingViolation)
}
