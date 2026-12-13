package payloads

// 线载荷的编解码保真：ShellEventData 已从 protocol 迁回 shell，字段 / 标签不得漂移。
// 断言口径与原协议包保持一致：编码后再解码，结构体必须与原文完全相等。

import (
	"reflect"
	"testing"

	"github.com/NouSart/sump/protocol"
)

func TestShellEventDataRoundTrip(t *testing.T) {
	cases := []struct {
		name  string
		value ShellEventData
	}{
		{
			name: "完整补报",
			value: ShellEventData{
				Approval: &protocol.CommandApprovalResult{
					Version: 1, ItemID: "item-1", DecisionID: "d-1", Decision: "allow",
					PlanDigest: "sha256:abc", PolicyVersion: "p1", ReasonCode: "ok", ValidForMS: 5000,
					Feedback: protocol.ModelFeedback{Summary: "安全", Unknowns: []string{"网络"}, RuleIDs: []string{"R1"}},
				},
				Command: "Get-Process", WorkDir: "sub", Shell: "pwsh",
				ExitCode: 0, Stdout: "out", Stderr: "err",
				StdoutBytes: 3, StderrBytes: 3,
				TimedOut: false, Truncated: true, DurationMS: 1234, Error: "",
			},
		},
		{
			name:  "未执行",
			value: ShellEventData{Command: "x", Error: "已取消，未执行", ExitCode: -1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := protocol.EncodePayload(tc.value)
			if err != nil {
				t.Fatalf("编码失败: %v", err)
			}
			var got ShellEventData
			if err := protocol.DecodeRaw(raw, &got); err != nil {
				t.Fatalf("解码失败: %v", err)
			}
			if !reflect.DeepEqual(tc.value, got) {
				t.Fatalf("编解码后不一致:\n原值: %+v\n结果: %+v", tc.value, got)
			}
		})
	}
}
