package spv2

import (
	"errors"
	"fmt"
	"testing"
)

func TestErrorCode(t *testing.T) {
	e := ErrCode(CodePermissionDenied, "no", false, map[string]any{"x": 1})
	if !IsCode(e, CodePermissionDenied) {
		t.Fatal("IsCode failed")
	}
	if IsCode(errors.New("plain"), CodePermissionDenied) {
		t.Fatal("plain error must not match")
	}
	if e.Error() == "" {
		t.Fatal("Error() empty")
	}
	var nilErr *Error
	if nilErr.Error() != "" {
		t.Fatal("nil error should be empty")
	}
	if !IsCode(fmt.Errorf("%w: %w", e, ErrConnClosed), CodePermissionDenied) {
		t.Fatal("出站调用附带底层断线原因时应保留协议错误码")
	}
	if IsCode(nilErr, CodePermissionDenied) || IsCode(nil, CodePermissionDenied) {
		t.Fatal("空错误不能匹配协议错误码")
	}
}
