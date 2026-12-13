package server

// deliver 归属矩阵的同包单测（守卫按文件定位跑 ./server）。
// 第四步 B4：判定只看身份（kind + id）与账本事实，帧里自带的 authority 不参与。
import (
	"testing"

	"github.com/NouSart/sump/spv2"
)

func TestDeliverAuthorizedMatrix(t *testing.T) {
	work := spv2.Work{Agent: spv2.AgentRef("reasoner"), Owner: spv2.HumanRef("owner")}
	// 身份即够，不要求任何 authority 标注。
	if !deliverAuthorized(work, "agent", "reasoner") {
		t.Fatal("work.agent 身份应允许（不依赖 authority）")
	}
	if !deliverAuthorized(work, "human", "owner") {
		t.Fatal("work.owner 身份应允许（不依赖 authority）")
	}
	for _, tc := range []struct {
		name string
		kind string
		id   string
	}{
		{"冒充 agent 的陌生身份", "agent", "intruder"},
		{"agent kind 但用 owner 的身份", "agent", "owner"},
		{"human kind 但用 agent 的身份", "human", "reasoner"},
		{"服务身份不能 deliver", "service", "qq"},
		{"匿名", "agent", ""},
		{"空白身份", "human", "  "},
	} {
		if deliverAuthorized(work, tc.kind, tc.id) {
			t.Fatalf("%s 不应允许: %s:%q", tc.name, tc.kind, tc.id)
		}
	}
	// 红队：帧里自称 runtime / owner 也不能带来权限——判定入口只看连接身份，
	// 这里等价于「自称 runtime 但身份不是 work.agent」。
	if deliverAuthorized(work, "agent", spv2.AgentRef("intruder").WithAuthority(spv2.AuthorityRuntime).ID) {
		t.Fatal("自称 runtime 但不是该 work 的 agent 不得 deliver")
	}
	if deliverAuthorized(work, "human", spv2.Ref{Kind: "human", ID: "intruder", Authority: spv2.AuthorityOwner}.ID) {
		t.Fatal("自称 owner 但不是该 work 的 owner 不得 deliver")
	}
}
