package spv2

import "errors"

// 标准错误码。
const (
	CodeInvalidArgument   = "invalid_argument"
	CodeNotFound          = "not_found"
	CodeConflict          = "conflict"
	CodeDeadlineExceeded  = "deadline_exceeded"
	CodeCancelled         = "cancelled"
	CodePermissionDenied  = "permission_denied"
	CodeResourceExhausted = "resource_exhausted"
	CodeUnavailable       = "unavailable"
	CodeInternal          = "internal"
	CodeStalled           = "stalled"
	CodeNotSupported      = "not_supported"
)

// RetryableByCode 是 spec §8 错误码表的唯一机器可读副本：
// 任何调用方想按码决定能不能重试，都应查这里，而不是各自猜。
func RetryableByCode(code string) bool {
	switch code {
	case CodeDeadlineExceeded, CodeResourceExhausted, CodeUnavailable, CodeInternal:
		return true
	default: // invalid_argument / not_found / conflict / cancelled / permission_denied / stalled / not_supported
		return false
	}
}

// ErrCode 返回一个 *Error。
func ErrCode(code, msg string, retryable bool, details map[string]any) *Error {
	return &Error{Code: code, Message: msg, Retryable: retryable, Details: details}
}

// IsCode 检查错误链中第一个协议错误的错误码，保留出站调用包装的底层原因。
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e != nil && e.Code == code
}
