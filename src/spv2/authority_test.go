package spv2

import "testing"

// 参考授权助手只看身份与账本事实：帧里自带的 authority 不参与判定（第四步 B4）。

func authorityWork() Work {
	return Work{
		ID: "w1", Root: "w1", Class: ClassThread,
		Owner: HumanRef("owner"), Agent: AgentRef("reasoner"),
		Participants: []Participant{{Actor: AgentRef("worker"), Role: "member", Status: "active"}},
	}
}

func TestAuthorizeDeliver(t *testing.T) {
	w := authorityWork()
	// authority 字段为空也放行：判定只看身份（kind + id）与账本事实。
	if err := AuthorizeDeliver(w, Ref{Kind: "human", ID: "owner"}); err != nil {
		t.Fatalf("work 的 owner 应可 deliver（不依赖 authority 字段）: %v", err)
	}
	// 身份就是 work.agent：不需要任何 authority 标注（帧里自报的 runtime 不构成权限）。
	if err := AuthorizeDeliver(w, AgentRef("reasoner")); err != nil {
		t.Fatal(err)
	}
	if err := AuthorizeDeliver(w, AgentRef("worker")); err == nil {
		t.Fatal("participant must not deliver")
	}
	// 红队：自称 runtime / owner 但不是该 work 的 agent / owner，一律拒绝。
	if err := AuthorizeDeliver(w, AgentRef("mallory").WithAuthority(AuthorityRuntime)); err == nil {
		t.Fatal("冒充 runtime 的陌生 agent 不得 deliver")
	}
	if err := AuthorizeDeliver(w, ServiceRef("mallory").WithAuthority(AuthorityOwner)); err == nil {
		t.Fatal("冒充 owner 的陌生服务不得 deliver")
	}
	if err := AuthorizeDeliver(w, AgentRef("owner").WithAuthority(AuthorityOwner)); err == nil {
		t.Fatal("kind 与账本事实不符（agent 自称 owner id）不得 deliver")
	}
	if err := AuthorizeDeliver(w, Ref{Kind: "agent"}); err == nil {
		t.Fatal("匿名不得 deliver")
	}
}

func TestAuthorizeControl(t *testing.T) {
	w := authorityWork()
	if err := AuthorizeControl(w, Ref{Kind: "human", ID: "owner"}); err != nil {
		t.Fatalf("work 的 owner 应可控制（不依赖 authority 字段）: %v", err)
	}
	if err := AuthorizeControl(w, AgentRef("reasoner")); err != nil {
		t.Fatal(err)
	}
	if err := AuthorizeControl(w, AgentRef("mallory").WithAuthority(AuthorityRuntime)); err == nil {
		t.Fatal("冒充 runtime 的非 agent 不得控制 work")
	}
	if err := AuthorizeControl(w, HumanRef("mallory").WithAuthority(AuthorityOwner)); err == nil {
		t.Fatal("冒充 owner 的非 owner 不得控制 work")
	}
}

func TestAuthorizeMessage(t *testing.T) {
	w := authorityWork()
	if err := AuthorizeMessage(w, Ref{Kind: "human", ID: "owner"}); err != nil {
		t.Fatalf("work 的 owner 应可 message（不依赖 authority 字段）: %v", err)
	}
	if err := AuthorizeMessage(w, AgentRef("worker")); err != nil {
		t.Fatal(err)
	}
	if err := AuthorizeMessage(w, AgentRef("mallory").WithAuthority(AuthorityOwner)); err == nil {
		t.Fatal("非 owner 的 human/agent 冒充 owner 不得 message")
	}
	if err := AuthorizeMessage(w, AgentRef("reasoner")); err != nil {
		t.Fatalf("work 的 agent 发消息应放行（authority 不参与判定）: %v", err)
	}
	if err := AuthorizeMessage(w, AgentRef("stranger")); err == nil {
		t.Fatal("stranger must be rejected")
	}
	if err := AuthorizeMessage(w, Ref{Kind: "agent"}); err == nil {
		t.Fatal("匿名不得 message")
	}
}
