//go:build !windows

package store

import (
	"errors"
	"io/fs"
)

// isFileOccupied：POSIX 语义下 rename 覆盖不受「目标被打开」影响，不存在
// Windows 那类占用错误；这里保守地把权限类错误视为可重试（例如网络文件
// 系统的瞬态状态），重试有上限，耗尽后如实报错。
func isFileOccupied(err error) bool {
	return errors.Is(err, fs.ErrPermission)
}
