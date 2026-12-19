package protocol

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func sampleLocalJudgmentView() *LocalJudgmentView {
	return &LocalJudgmentView{
		JudgmentID:  "session.judgment:01J9Z6Q8Y5V4K3M2N1P0R7T6S5",
		Work:        "w-judgment-1",
		CallID:      "call-01J9Z6Q8Y5V4K3M2N1P0R7T6S5",
		Kind:        LocalJudgmentKindExecutionUnknown,
		Producer:    "session",
		PolicyKey:   "wait_timeout_ms",
		PolicyValue: "60000",
		Basis: []LocalJudgmentBasis{
			{
				Category: "calls_state",
				Summary:  "observe=not_waiting exec=unknown phase=orphaned；这是 session 的判断，不是工具终态",
				Ref:      "call-01J9Z6Q8Y5V4K3M2N1P0R7T6S5",
				At:       "2026-12-19T11:00:00Z",
			},
			{
				Category: "signed_verified",
				Summary:  "等待期内未收到任何已签核验的终态补报",
				Ref:      "signed-reports:0",
				At:       "2026-12-19T11:00:00Z",
			},
		},
		Uncertainty:       "execution_outcome_unknown",
		RecommendedAction: "verify_or_escalate",
		RevisesID:         "session.judgment:01J9Z6Q8Y5V4K3M2N1P0R7T6S4",
		CreatedAt:         "2026-12-19T11:00:00.123456789Z",
	}
}

func TestLocalJudgmentViewShape(t *testing.T) {
	want := []struct {
		name string
		typ  string
		key  string
	}{
		{"JudgmentID", "string", "judgment_id"},
		{"Work", "string", "work"},
		{"CallID", "string", "call_id"},
		{"Kind", "string", "kind"},
		{"Producer", "string", "producer"},
		{"PolicyKey", "string", "policy_key"},
		{"PolicyValue", "string", "policy_value"},
		{"Basis", "[]protocol.LocalJudgmentBasis", "basis"},
		{"Uncertainty", "string", "uncertainty"},
		{"RecommendedAction", "string", "recommended_action"},
		{"RevisesID", "string", "revises_id"},
		{"CreatedAt", "string", "created_at"},
	}
	typ := reflect.TypeOf(LocalJudgmentView{})
	if typ.NumField() != len(want) {
		t.Fatalf("LocalJudgmentView 字段数=%d，期望 %d", typ.NumField(), len(want))
	}
	for i, w := range want {
		f := typ.Field(i)
		if f.Name != w.name || f.Type.String() != w.typ {
			t.Fatalf("LocalJudgmentView 第 %d 字段=%s %s，期望 %s %s", i, f.Name, f.Type, w.name, w.typ)
		}
		msgTag, jsonTag := f.Tag.Get("msgpack"), f.Tag.Get("json")
		if msgTag != w.key+",omitempty" || jsonTag != w.key+",omitempty" {
			t.Fatalf("LocalJudgmentView.%s tag msgpack=%q json=%q，期望同键 %q 且零值省略", f.Name, msgTag, jsonTag, w.key+",omitempty")
		}
		if typeMentions(f.Type, reflect.TypeOf(StepJudgement{})) {
			t.Fatalf("LocalJudgmentView.%s 不得复用 StepJudgement", f.Name)
		}
	}

	basisWant := []struct {
		name string
		key  string
	}{
		{"Category", "category"},
		{"Summary", "summary"},
		{"Ref", "ref"},
		{"At", "at"},
	}
	basisTyp := reflect.TypeOf(LocalJudgmentBasis{})
	if basisTyp.NumField() != len(basisWant) {
		t.Fatalf("LocalJudgmentBasis 字段数=%d，期望 %d", basisTyp.NumField(), len(basisWant))
	}
	for i, w := range basisWant {
		f := basisTyp.Field(i)
		if f.Name != w.name || f.Type.Kind() != reflect.String {
			t.Fatalf("LocalJudgmentBasis 第 %d 字段=%s %s，期望 %s string", i, f.Name, f.Type, w.name)
		}
		msgTag, jsonTag := f.Tag.Get("msgpack"), f.Tag.Get("json")
		if msgTag != w.key+",omitempty" || jsonTag != w.key+",omitempty" {
			t.Fatalf("LocalJudgmentBasis.%s tag msgpack=%q json=%q，期望同键 %q 且零值省略", f.Name, msgTag, jsonTag, w.key+",omitempty")
		}
	}

	stepJudgement := reflect.TypeOf(StepJudgement{})
	got := make([]string, 0, stepJudgement.NumField())
	for i := 0; i < stepJudgement.NumField(); i++ {
		got = append(got, stepJudgement.Field(i).Name)
	}
	if strings.Join(got, ",") != "Status,Title,Note,Silent" {
		t.Fatalf("StepJudgement 既有形状被改动: %v", got)
	}
}

func TestJudgmentResponseFieldShape(t *testing.T) {
	openTyp := reflect.TypeOf(StepOpenResponse{})
	openWant := []string{
		"Claimed", "ClaimID", "LeaseUntil", "Scope", "Context", "Phase",
		"Redispatch", "CompletedAck", "Deliver", "Warnings", "Cap", "Judgment",
	}
	if openTyp.NumField() != len(openWant) {
		t.Fatalf("StepOpenResponse 字段数=%d，期望 %d（旧 11 + Judgment）", openTyp.NumField(), len(openWant))
	}
	for i, name := range openWant {
		if openTyp.Field(i).Name != name {
			t.Fatalf("StepOpenResponse 第 %d 字段=%s，期望 %s", i, openTyp.Field(i).Name, name)
		}
	}
	assertJudgmentField(t, openTyp.Field(len(openWant)-1))

	ctxTyp := reflect.TypeOf(ContextResponse{})
	ctxWant := []string{
		"Schema", "SnapshotID", "ExpiresAt", "Messages", "Task", "Work",
		"Degraded", "Warnings", "AssembledAt", "TriggerState", "Completed", "Judgment",
	}
	if ctxTyp.NumField() != len(ctxWant) {
		t.Fatalf("ContextResponse 字段数=%d，期望 %d（旧 11 + Judgment）", ctxTyp.NumField(), len(ctxWant))
	}
	for i, name := range ctxWant {
		if ctxTyp.Field(i).Name != name {
			t.Fatalf("ContextResponse 第 %d 字段=%s，期望 %s", i, ctxTyp.Field(i).Name, name)
		}
	}
	assertJudgmentField(t, ctxTyp.Field(len(ctxWant)-1))

	for _, typ := range []reflect.Type{openTyp, ctxTyp} {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if typeMentions(f.Type, reflect.TypeOf(StepJudgement{})) {
				t.Fatalf("%s.%s 不得复用 StepJudgement", typ.Name(), f.Name)
			}
		}
	}
}

func assertJudgmentField(t *testing.T, f reflect.StructField) {
	t.Helper()
	if f.Name != "Judgment" {
		t.Fatalf("新增字段名=%s，期望 Judgment", f.Name)
	}
	if f.Type != reflect.TypeOf((*LocalJudgmentView)(nil)) {
		t.Fatalf("Judgment 类型=%s，期望 *LocalJudgmentView", f.Type)
	}
	if f.Tag.Get("msgpack") != "judgment,omitempty" || f.Tag.Get("json") != "judgment,omitempty" {
		t.Fatalf("Judgment tag msgpack=%q json=%q，期望同键 judgment,omitempty", f.Tag.Get("msgpack"), f.Tag.Get("json"))
	}
}

func typeMentions(typ, target reflect.Type) bool {
	if typ == target || typ == reflect.PointerTo(target) {
		return true
	}
	switch typ.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return typeMentions(typ.Elem(), target)
	case reflect.Map:
		return typeMentions(typ.Key(), target) || typeMentions(typ.Elem(), target)
	default:
		return false
	}
}

func assertJudgmentOnWire(t *testing.T, raw []byte, label string, full bool) {
	t.Helper()
	var wire map[string]any
	if err := DecodeRaw(raw, &wire); err != nil {
		t.Fatalf("%s msgpack 解码失败: %v", label, err)
	}
	for _, forbidden := range []string{"judgments", "local_judgments"} {
		if _, has := wire[forbidden]; has {
			t.Fatalf("%s 不得出现复数/表名字段 %q: %v", label, forbidden, wire)
		}
	}
	judgment, ok := wire["judgment"].(map[string]any)
	if !ok {
		t.Fatalf("%s 的 judgment 应为单个对象: %#v", label, wire["judgment"])
	}
	expectedWire := map[string]bool{
		"judgment_id": true, "work": true, "call_id": true, "kind": true, "producer": true,
		"policy_key": true, "policy_value": true, "basis": true, "uncertainty": true,
		"recommended_action": true, "revises_id": true, "created_at": true,
	}
	if full {
		if len(judgment) != len(expectedWire) {
			t.Fatalf("%s judgment 键数=%d，期望 %d: %v", label, len(judgment), len(expectedWire), keysOf(judgment))
		}
		for key := range expectedWire {
			if _, has := judgment[key]; !has {
				t.Fatalf("%s judgment 缺少键 %q: %v", label, key, keysOf(judgment))
			}
		}
		basis, ok := judgment["basis"].([]any)
		if !ok || len(basis) != 2 {
			t.Fatalf("%s judgment.basis 应为 2 项数组: %#v", label, judgment["basis"])
		}
		first, ok := basis[0].(map[string]any)
		if !ok || first["category"] != "calls_state" || first["summary"] == "" || first["ref"] == "" || first["at"] == "" {
			t.Fatalf("%s judgment.basis[0] 形状不对: %#v", label, basis[0])
		}
	}
}

func TestJudgmentResponseRoundTrip(t *testing.T) {
	view := sampleLocalJudgmentView()

	open := StepOpenResponse{
		Claimed:    true,
		ClaimID:    "claim-j1",
		LeaseUntil: "2026-12-19T12:00:00Z",
		Scope:      "work",
		Context:    &ContextResponse{Schema: "context/2", TriggerState: "running"},
		Phase:      "reason",
		Warnings:   []string{"step warning"},
		Cap:        "tok-j1",
		Judgment:   view,
	}
	openRaw, err := EncodePayload(open)
	if err != nil {
		t.Fatal(err)
	}
	assertJudgmentOnWire(t, openRaw, "StepOpenResponse msgpack", true)
	if openRaw2, err := EncodePayload(open); err != nil || !bytes.Equal(openRaw2, openRaw) {
		t.Fatalf("msgpack 编码不稳定: err=%v", err)
	}
	var openBack StepOpenResponse
	if err := DecodeRaw(openRaw, &openBack); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(open, openBack) {
		t.Fatalf("StepOpenResponse msgpack 往返不符:\n in=%+v\nout=%+v", open, openBack)
	}
	if openBack.Context != nil && openBack.Context.Judgment != nil {
		t.Fatal("step_open 顶层带 Judgment 时内嵌 Context 不应重复带投影")
	}
	openJSON, err := json.Marshal(open)
	if err != nil {
		t.Fatal(err)
	}
	var openWireJSON map[string]any
	if err := json.Unmarshal(openJSON, &openWireJSON); err != nil {
		t.Fatal(err)
	}
	if _, ok := openWireJSON["judgment"].(map[string]any); !ok {
		t.Fatalf("StepOpenResponse JSON 的 judgment 应为单个对象: %s", openJSON)
	}
	for _, key := range []string{"judgment_id", "work", "call_id", "kind", "producer", "policy_key", "policy_value", "basis", "uncertainty", "recommended_action", "revises_id", "created_at"} {
		if _, has := openWireJSON["judgment"].(map[string]any)[key]; !has {
			t.Fatalf("StepOpenResponse JSON judgment 缺少键 %q: %s", key, openJSON)
		}
	}
	var openBackJSON StepOpenResponse
	if err := json.Unmarshal(openJSON, &openBackJSON); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(open, openBackJSON) {
		t.Fatalf("StepOpenResponse JSON 往返不符:\n in=%+v\nout=%+v", open, openBackJSON)
	}

	ctx := ContextResponse{
		Schema:       "context/2",
		SnapshotID:   "snap-j1",
		ExpiresAt:    "2026-12-19T12:05:00Z",
		Messages:     []LLMMessage{{Role: "user", Content: "请查看判断"}},
		Task:         Task{ID: "t-j1", ConversationID: "c-j1"},
		Work:         WorkView{ID: "w-judgment-1", Task: "t-j1", Status: "running"},
		Degraded:     &Degraded{Level: "warn", Reason: "judgment"},
		Warnings:     []string{"context warning"},
		AssembledAt:  "2026-12-19T11:59:00Z",
		TriggerState: "running",
		Completed:    false,
		Judgment:     view,
	}
	ctxRaw, err := EncodePayload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertJudgmentOnWire(t, ctxRaw, "ContextResponse msgpack", true)
	var ctxBack ContextResponse
	if err := DecodeRaw(ctxRaw, &ctxBack); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ctx, ctxBack) {
		t.Fatalf("ContextResponse msgpack 往返不符:\n in=%+v\nout=%+v", ctx, ctxBack)
	}
	ctxJSON, err := json.Marshal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ctxWireJSON map[string]any
	if err := json.Unmarshal(ctxJSON, &ctxWireJSON); err != nil {
		t.Fatal(err)
	}
	ctxJudgment, ok := ctxWireJSON["judgment"].(map[string]any)
	if !ok {
		t.Fatalf("ContextResponse JSON 的 judgment 应为单个对象: %s", ctxJSON)
	}
	for _, key := range []string{"judgment_id", "work", "call_id", "kind", "producer", "policy_key", "policy_value", "basis", "uncertainty", "recommended_action", "revises_id", "created_at"} {
		if _, has := ctxJudgment[key]; !has {
			t.Fatalf("ContextResponse JSON judgment 缺少键 %q: %s", key, ctxJSON)
		}
	}
	var ctxBackJSON ContextResponse
	if err := json.Unmarshal(ctxJSON, &ctxBackJSON); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ctx, ctxBackJSON) {
		t.Fatalf("ContextResponse JSON 往返不符:\n in=%+v\nout=%+v", ctx, ctxBackJSON)
	}
}

func TestJudgmentZeroValuesOmitted(t *testing.T) {
	view := &LocalJudgmentView{
		JudgmentID:        "session.judgment:01J9Z6Q8Y5V4K3M2N1P0R7T6S6",
		Work:              "w-judgment-2",
		Kind:              LocalJudgmentKindWaitExpired,
		Producer:          "session",
		Uncertainty:       "execution_outcome_unknown",
		RecommendedAction: "wait",
	}
	resp := StepOpenResponse{Claimed: true, ClaimID: "claim-j2", Phase: "reason", Judgment: view}
	raw, err := EncodePayload(resp)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := DecodeRaw(raw, &wire); err != nil {
		t.Fatal(err)
	}
	judgment := wire["judgment"].(map[string]any)
	wantKeys := map[string]bool{
		"judgment_id": true, "work": true, "kind": true, "producer": true,
		"uncertainty": true, "recommended_action": true,
	}
	if len(judgment) != len(wantKeys) {
		t.Fatalf("零值字段不应上线，实际 judgment=%v", keysOf(judgment))
	}
	for key := range wantKeys {
		if _, has := judgment[key]; !has {
			t.Fatalf("带值字段 %q 不应被省略: %v", key, keysOf(judgment))
		}
	}
	for _, zeroKey := range []string{"call_id", "policy_key", "policy_value", "basis", "revises_id", "created_at"} {
		if _, has := judgment[zeroKey]; has {
			t.Fatalf("零值字段 %q 不应上线: %v", zeroKey, keysOf(judgment))
		}
	}
	jsonRaw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var jsonWire map[string]any
	if err := json.Unmarshal(jsonRaw, &jsonWire); err != nil {
		t.Fatal(err)
	}
	jsonJudgment := jsonWire["judgment"].(map[string]any)
	if len(jsonJudgment) != len(wantKeys) {
		t.Fatalf("JSON 零值字段不应上线，实际 keys=%v", keysOf(jsonJudgment))
	}
	for _, zeroKey := range []string{"call_id", "policy_key", "policy_value", "basis", "revises_id", "created_at"} {
		if _, has := jsonJudgment[zeroKey]; has {
			t.Fatalf("JSON 零值字段 %q 不应上线: %v", zeroKey, keysOf(jsonJudgment))
		}
	}

	for _, tc := range []struct {
		name string
		in   any
		json string
	}{
		{"step_open", StepOpenResponse{Claimed: true, ClaimID: "c", Phase: "reason"}, "claimed"},
		{"context", ContextResponse{Schema: "context/2", SnapshotID: "s"}, "schema"},
	} {
		raw, err := EncodePayload(tc.in)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var m map[string]any
		if err := DecodeRaw(raw, &m); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, has := m["judgment"]; has {
			t.Fatalf("%s 缺省 Judgment 时 msgpack 不应上线该键: %v", tc.name, keysOf(m))
		}
		jraw, err := json.Marshal(tc.in)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var jm map[string]any
		if err := json.Unmarshal(jraw, &jm); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, has := jm["judgment"]; has {
			t.Fatalf("%s 缺省 Judgment 时 JSON 不应上线该键: %s", tc.name, jraw)
		}
		if _, has := jm[tc.json]; !has {
			t.Fatalf("%s 旧字段 %q 不应消失: %s", tc.name, tc.json, jraw)
		}
	}
}

type oldContextWire struct {
	Schema       string       `msgpack:"schema" json:"schema"`
	SnapshotID   string       `msgpack:"snapshot_id" json:"snapshot_id"`
	ExpiresAt    string       `msgpack:"expires_at" json:"expires_at"`
	Messages     []LLMMessage `msgpack:"messages" json:"messages"`
	Task         Task         `msgpack:"task" json:"task"`
	Work         WorkView     `msgpack:"work" json:"work"`
	Degraded     *Degraded    `msgpack:"degraded,omitempty" json:"degraded,omitempty"`
	Warnings     []string     `msgpack:"warnings,omitempty" json:"warnings,omitempty"`
	AssembledAt  string       `msgpack:"assembled_at" json:"assembled_at"`
	TriggerState string       `msgpack:"trigger_state,omitempty" json:"trigger_state,omitempty"`
	Completed    bool         `msgpack:"completed,omitempty" json:"completed,omitempty"`
}

type oldStepOpenWire struct {
	Claimed      bool             `msgpack:"claimed" json:"claimed"`
	ClaimID      string           `msgpack:"claim_id,omitempty" json:"claim_id,omitempty"`
	LeaseUntil   string           `msgpack:"lease_until,omitempty" json:"lease_until,omitempty"`
	Scope        string           `msgpack:"scope,omitempty" json:"scope,omitempty"`
	Context      *oldContextWire  `msgpack:"context,omitempty" json:"context,omitempty"`
	Phase        string           `msgpack:"phase" json:"phase"`
	Redispatch   []RedispatchItem `msgpack:"redispatch,omitempty" json:"redispatch,omitempty"`
	CompletedAck bool             `msgpack:"completed_ack,omitempty" json:"completed_ack,omitempty"`
	Deliver      *DeliveryIntent  `msgpack:"deliver,omitempty" json:"deliver,omitempty"`
	Warnings     []string         `msgpack:"warnings,omitempty" json:"warnings,omitempty"`
	Cap          string           `msgpack:"cap,omitempty" json:"cap,omitempty"`
}

func TestJudgmentOldWireCompatibility(t *testing.T) {
	msgs := []LLMMessage{{Role: "user", Content: "旧消息"}}
	task := Task{ID: "t-old", ConversationID: "c-old"}
	work := WorkView{ID: "w-old", Task: "t-old", Status: "running"}
	degraded := &Degraded{Level: "warn", Reason: "旧降级"}
	redispatch := []RedispatchItem{{CallID: "call-old", Service: "svc-old", Action: "act-old", Sync: true}}
	deliver := &DeliveryIntent{DeliverID: "dlv-old", Payload: DeliverPayload{Text: "旧答复"}}

	oldCtx := oldContextWire{
		Schema: "context/2", SnapshotID: "snap-old", ExpiresAt: "2026-12-19T12:05:00Z",
		Messages: msgs, Task: task, Work: work, Degraded: degraded, Warnings: []string{"cw"},
		AssembledAt: "2026-12-19T11:59:00Z", TriggerState: "running", Completed: true,
	}
	newCtx := ContextResponse{
		Schema: "context/2", SnapshotID: "snap-old", ExpiresAt: "2026-12-19T12:05:00Z",
		Messages: msgs, Task: task, Work: work, Degraded: degraded, Warnings: []string{"cw"},
		AssembledAt: "2026-12-19T11:59:00Z", TriggerState: "running", Completed: true,
	}
	oldCtxRaw, err := EncodePayload(oldCtx)
	if err != nil {
		t.Fatal(err)
	}
	newCtxRaw, err := EncodePayload(newCtx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(oldCtxRaw, newCtxRaw) {
		t.Fatalf("ContextResponse 无 Judgment 时 msgpack 形状应逐字节等同旧 11 字段")
	}
	oldCtxJSON, err := json.Marshal(oldCtx)
	if err != nil {
		t.Fatal(err)
	}
	newCtxJSON, err := json.Marshal(newCtx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(oldCtxJSON, newCtxJSON) {
		t.Fatalf("ContextResponse 无 Judgment 时 JSON 形状应逐字节等同旧 11 字段:\nold=%s\nnew=%s", oldCtxJSON, newCtxJSON)
	}
	if bytes.Contains(newCtxRaw, []byte("judgment")) || bytes.Contains(newCtxJSON, []byte("judgment")) {
		t.Fatal("缺省 Judgment 时线路不应出现 judgment 键")
	}

	oldOpen := oldStepOpenWire{
		Claimed: true, ClaimID: "claim-old", LeaseUntil: "2026-12-19T12:00:00Z", Scope: "task",
		Context: &oldCtx, Phase: "reason", Redispatch: redispatch, CompletedAck: true,
		Deliver: deliver, Warnings: []string{"ow"}, Cap: "tok-old",
	}
	newOpen := StepOpenResponse{
		Claimed: true, ClaimID: "claim-old", LeaseUntil: "2026-12-19T12:00:00Z", Scope: "task",
		Context: &newCtx, Phase: "reason", Redispatch: redispatch, CompletedAck: true,
		Deliver: deliver, Warnings: []string{"ow"}, Cap: "tok-old",
	}
	oldOpenRaw, err := EncodePayload(oldOpen)
	if err != nil {
		t.Fatal(err)
	}
	newOpenRaw, err := EncodePayload(newOpen)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(oldOpenRaw, newOpenRaw) {
		t.Fatalf("StepOpenResponse 无 Judgment 时 msgpack 形状应逐字节等同旧 11 字段")
	}
	oldOpenJSON, err := json.Marshal(oldOpen)
	if err != nil {
		t.Fatal(err)
	}
	newOpenJSON, err := json.Marshal(newOpen)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(oldOpenJSON, newOpenJSON) {
		t.Fatalf("StepOpenResponse 无 Judgment 时 JSON 形状应逐字节等同旧 11 字段:\nold=%s\nnew=%s", oldOpenJSON, newOpenJSON)
	}
	if bytes.Contains(newOpenRaw, []byte("judgment")) || bytes.Contains(newOpenJSON, []byte("judgment")) {
		t.Fatal("缺省 Judgment 时线路不应出现 judgment 键")
	}

	var newCtxBack ContextResponse
	if err := DecodeRaw(oldCtxRaw, &newCtxBack); err != nil {
		t.Fatal(err)
	}
	if newCtxBack.Judgment != nil || !reflect.DeepEqual(newCtx, newCtxBack) {
		t.Fatalf("新解码器读旧 ContextResponse 应保持旧语义且 Judgment=nil: %+v", newCtxBack)
	}
	var newCtxJSONBack ContextResponse
	if err := json.Unmarshal(oldCtxJSON, &newCtxJSONBack); err != nil {
		t.Fatal(err)
	}
	if newCtxJSONBack.Judgment != nil || !reflect.DeepEqual(newCtx, newCtxJSONBack) {
		t.Fatalf("新解码器读旧 ContextResponse JSON 应保持旧语义且 Judgment=nil: %+v", newCtxJSONBack)
	}
	var newOpenBack StepOpenResponse
	if err := DecodeRaw(oldOpenRaw, &newOpenBack); err != nil {
		t.Fatal(err)
	}
	if newOpenBack.Judgment != nil || newOpenBack.Context == nil || newOpenBack.Context.Judgment != nil ||
		newOpenBack.ClaimID != "claim-old" || newOpenBack.Phase != "reason" {
		t.Fatalf("新解码器读旧 StepOpenResponse 应保持旧语义且 Judgment=nil: %+v", newOpenBack)
	}
	var newOpenJSONBack StepOpenResponse
	if err := json.Unmarshal(oldOpenJSON, &newOpenJSONBack); err != nil {
		t.Fatal(err)
	}
	if newOpenJSONBack.Judgment != nil || newOpenJSONBack.Context == nil || newOpenJSONBack.Context.Judgment != nil ||
		newOpenJSONBack.ClaimID != "claim-old" {
		t.Fatalf("新解码器读旧 StepOpenResponse JSON 应保持旧语义且 Judgment=nil: %+v", newOpenJSONBack)
	}

	withJudgment := newOpen
	withJudgment.Judgment = sampleLocalJudgmentView()
	withJudgmentRaw, err := EncodePayload(withJudgment)
	if err != nil {
		t.Fatal(err)
	}
	withJudgmentJSON, err := json.Marshal(withJudgment)
	if err != nil {
		t.Fatal(err)
	}
	var oldOpenBack oldStepOpenWire
	if err := DecodeRaw(withJudgmentRaw, &oldOpenBack); err != nil {
		t.Fatalf("旧解码器读带 judgment 的 StepOpenResponse 不应报错: %v", err)
	}
	if oldOpenBack.ClaimID != "claim-old" || oldOpenBack.Phase != "reason" || oldOpenBack.Context == nil || oldOpenBack.Context.Schema != "context/2" {
		t.Fatalf("旧解码器应保留既有字段并忽略未知 judgment: %+v", oldOpenBack)
	}
	var oldOpenJSONBack oldStepOpenWire
	if err := json.Unmarshal(withJudgmentJSON, &oldOpenJSONBack); err != nil {
		t.Fatalf("旧 JSON 解码器读带 judgment 的 StepOpenResponse 不应报错: %v", err)
	}
	if oldOpenJSONBack.ClaimID != "claim-old" || oldOpenJSONBack.Phase != "reason" {
		t.Fatalf("旧 JSON 解码器应保留既有字段并忽略未知 judgment: %+v", oldOpenJSONBack)
	}
	var oldCtxBack oldContextWire
	if err := DecodeRaw(mustEncode(t, ContextResponse{Schema: "context/2", SnapshotID: "snap-j", Judgment: sampleLocalJudgmentView()}), &oldCtxBack); err != nil {
		t.Fatalf("旧解码器读带 judgment 的 ContextResponse 不应报错: %v", err)
	}
	if oldCtxBack.Schema != "context/2" || oldCtxBack.SnapshotID != "snap-j" {
		t.Fatalf("旧解码器应保留 ContextResponse 既有字段并忽略 judgment: %+v", oldCtxBack)
	}
	var oldCtxJSONBack oldContextWire
	if err := json.Unmarshal(mustMarshalJSON(t, ContextResponse{Schema: "context/2", SnapshotID: "snap-j", Judgment: sampleLocalJudgmentView()}), &oldCtxJSONBack); err != nil {
		t.Fatalf("旧 JSON 解码器读带 judgment 的 ContextResponse 不应报错: %v", err)
	}
	if oldCtxJSONBack.Schema != "context/2" || oldCtxJSONBack.SnapshotID != "snap-j" {
		t.Fatalf("旧 JSON 解码器应保留 ContextResponse 既有字段并忽略 judgment: %+v", oldCtxJSONBack)
	}

	unknownWire := map[string]any{
		"claimed":          true,
		"phase":            "reason",
		"claim_id":         "claim-unknown",
		"future_top_field": map[string]any{"version": int64(2)},
		"judgment": map[string]any{
			"judgment_id":        "session.judgment:future",
			"kind":               "wait_expired",
			"future_nested":      map[string]any{"extra": "ignored"},
			"recommended_action": "wait",
		},
	}
	rawUnknown, err := EncodePayload(unknownWire)
	if err != nil {
		t.Fatal(err)
	}
	var decodedUnknown StepOpenResponse
	if err := DecodeRaw(rawUnknown, &decodedUnknown); err != nil {
		t.Fatalf("新解码器应忽略未知字段: %v", err)
	}
	if !decodedUnknown.Claimed || decodedUnknown.ClaimID != "claim-unknown" || decodedUnknown.Phase != "reason" ||
		decodedUnknown.Judgment == nil || decodedUnknown.Judgment.JudgmentID != "session.judgment:future" ||
		decodedUnknown.Judgment.Kind != LocalJudgmentKindWaitExpired || decodedUnknown.Judgment.RecommendedAction != "wait" {
		t.Fatalf("未知字段应被忽略且已知字段保真: %+v judgment=%+v", decodedUnknown, decodedUnknown.Judgment)
	}
	var decodedUnknownCtx ContextResponse
	if err := DecodeRaw(mustEncodeMap(t, map[string]any{
		"schema": "context/2", "snapshot_id": "snap-u", "future_top": 7,
		"judgment": map[string]any{"judgment_id": "j-u", "kind": "execution_unknown", "future": true},
	}), &decodedUnknownCtx); err != nil {
		t.Fatalf("ContextResponse 新解码器应忽略未知字段: %v", err)
	}
	if decodedUnknownCtx.Schema != "context/2" || decodedUnknownCtx.Judgment == nil || decodedUnknownCtx.Judgment.JudgmentID != "j-u" {
		t.Fatalf("ContextResponse 未知字段应被忽略且已知字段保真: %+v", decodedUnknownCtx)
	}
}

func mustEncode(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := EncodePayload(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mustEncodeMap(t *testing.T, m map[string]any) []byte {
	t.Helper()
	raw, err := EncodePayload(m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestJudgmentTriggerRoundTrips(t *testing.T) {
	if TriggerKindJudgment != "judgment" {
		t.Fatalf("trigger.kind judgment 词表值=%q", TriggerKindJudgment)
	}
	if LocalJudgmentKindWaitExpired != "wait_expired" || LocalJudgmentKindExecutionUnknown != "execution_unknown" {
		t.Fatalf("判断类别词表不符: %q / %q", LocalJudgmentKindWaitExpired, LocalJudgmentKindExecutionUnknown)
	}
	if TriggerKindJudgment == LocalJudgmentKindWaitExpired || TriggerKindJudgment == LocalJudgmentKindExecutionUnknown {
		t.Fatal("trigger.kind 与 local_judgments.kind 必须是分开的词表")
	}
	if LocalJudgmentKindWaitExpired == LocalJudgmentKindExecutionUnknown {
		t.Fatal("判断类别 wait_expired 与 execution_unknown 不得混同")
	}

	const judgmentID = "session.judgment:01J9Z6Q8Y5V4K3M2N1P0R7T6S9"
	payload := ResumePayload{Work: "w-j", Trigger: Trigger{Kind: TriggerKindJudgment, Item: judgmentID}}
	raw, err := EncodePayload(payload)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := DecodeRaw(raw, &wire); err != nil {
		t.Fatal(err)
	}
	triggerWire, ok := wire["trigger"].(map[string]any)
	if !ok || triggerWire["kind"] != "judgment" || triggerWire["item"] != judgmentID {
		t.Fatalf("ResumePayload 的 judgment 触发线路形状不对: %#v", wire["trigger"])
	}
	if _, has := wire["report"]; has {
		t.Fatalf("judgment 触发不携带 report: %v", wire)
	}
	for _, forbidden := range []string{"judgment", "local_judgment", "local_judgments", "report"} {
		if _, has := wire[forbidden]; has {
			t.Fatalf("ResumePayload 不应携带字段 %q: %v", forbidden, keysOf(wire))
		}
	}
	var back ResumePayload
	if err := DecodeRaw(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(payload, back) || back.Trigger.Kind != "judgment" || back.Trigger.Item != judgmentID || back.Report != nil {
		t.Fatalf("ResumePayload judgment 触发 msgpack 往返丢失: %+v", back)
	}
	jsonRaw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var backJSON ResumePayload
	if err := json.Unmarshal(jsonRaw, &backJSON); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(payload, backJSON) || backJSON.Trigger.Item != judgmentID || backJSON.Report != nil {
		t.Fatalf("ResumePayload judgment 触发 JSON 往返丢失: %+v", backJSON)
	}
	var jsonWire map[string]any
	if err := json.Unmarshal(jsonRaw, &jsonWire); err != nil {
		t.Fatal(err)
	}
	if _, has := jsonWire["report"]; has {
		t.Fatalf("judgment 触发 JSON 不应带 report: %s", jsonRaw)
	}

	trig := Trigger{Kind: TriggerKindJudgment, Item: judgmentID}
	trigRaw, err := EncodePayload(trig)
	if err != nil {
		t.Fatal(err)
	}
	var trigBack Trigger
	if err := DecodeRaw(trigRaw, &trigBack); err != nil {
		t.Fatal(err)
	}
	if trigBack != trig || trigBack.Item != judgmentID {
		t.Fatalf("Trigger judgment 往返丢失: %+v", trigBack)
	}
	trigJSON, err := json.Marshal(trig)
	if err != nil {
		t.Fatal(err)
	}
	var trigJSONBack Trigger
	if err := json.Unmarshal(trigJSON, &trigJSONBack); err != nil {
		t.Fatal(err)
	}
	if trigJSONBack != trig || trigJSONBack.Item != judgmentID {
		t.Fatalf("Trigger judgment JSON 往返丢失: %+v", trigJSONBack)
	}

	ctxReq := ContextRequest{Work: "w-j", Trigger: trig, Schema: "context/2"}
	ctxReqRaw, err := EncodePayload(ctxReq)
	if err != nil {
		t.Fatal(err)
	}
	var ctxReqBack ContextRequest
	if err := DecodeRaw(ctxReqRaw, &ctxReqBack); err != nil {
		t.Fatal(err)
	}
	if ctxReqBack != ctxReq {
		t.Fatalf("ContextRequest judgment 触发往返丢失: %+v", ctxReqBack)
	}

	resp := StepOpenResponse{
		Claimed: true, Phase: "reason",
		Judgment: &LocalJudgmentView{JudgmentID: judgmentID, Work: "w-j", Kind: LocalJudgmentKindExecutionUnknown, Producer: "session"},
	}
	respRaw, err := EncodePayload(resp)
	if err != nil {
		t.Fatal(err)
	}
	var respBack StepOpenResponse
	if err := DecodeRaw(respRaw, &respBack); err != nil {
		t.Fatal(err)
	}
	if respBack.Judgment == nil || respBack.Judgment.Kind != LocalJudgmentKindExecutionUnknown || respBack.Judgment.Kind == TriggerKindJudgment {
		t.Fatalf("判断类别往返被触发词表污染: %+v", respBack.Judgment)
	}
}

func assertFieldNames(t *testing.T, typ reflect.Type, want []string) {
	t.Helper()
	if typ.NumField() != len(want) {
		t.Fatalf("%s 字段数=%d，期望 %d", typ.Name(), typ.NumField(), len(want))
	}
	for i, name := range want {
		if typ.Field(i).Name != name {
			t.Fatalf("%s 第 %d 字段=%s，期望 %s", typ.Name(), i, typ.Field(i).Name, name)
		}
	}
}

func TestJudgmentNotInToolTerminalStructures(t *testing.T) {
	assertFieldNames(t, reflect.TypeOf(ResumeReport{}), []string{
		"SourceService", "RemoteItemID", "CallID", "Phase", "Text", "Data", "Final",
	})
	assertFieldNames(t, reflect.TypeOf(ResumePayload{}), []string{"Work", "Trigger", "Report", "Phase"})
	assertFieldNames(t, reflect.TypeOf(LLMMessage{}), []string{
		"Role", "Content", "ToolCalls", "ToolCallID", "Name", "ImageIDs",
	})
	assertFieldNames(t, reflect.TypeOf(LLMToolCall{}), []string{
		"ID", "Name", "Arguments", "Wake", "Sync", "Input",
	})
	assertFieldNames(t, reflect.TypeOf(StepOutcome{}), []string{"Calls", "Final", "Parked", "Failed"})
	assertFieldNames(t, reflect.TypeOf(StepCalls{}), []string{"Text", "ToolCalls", "Judgement"})
	assertFieldNames(t, reflect.TypeOf(StepFinal{}), []string{"Text", "Judgement", "Silent"})
	assertFieldNames(t, reflect.TypeOf(StepParked{}), []string{"Text", "Reason", "Judgement"})
	assertFieldNames(t, reflect.TypeOf(StepFailed{}), []string{"Text"})
	assertFieldNames(t, reflect.TypeOf(StepCommitResponse{}), []string{"Calls", "Deliver"})
	assertFieldNames(t, reflect.TypeOf(CallCommitItem{}), []string{"Index", "CallID", "State"})
	assertFieldNames(t, reflect.TypeOf(DeliveryIntent{}), []string{"DeliverID", "Payload"})

	viewType := reflect.TypeOf(LocalJudgmentView{})
	basisType := reflect.TypeOf(LocalJudgmentBasis{})
	for _, typ := range []reflect.Type{
		reflect.TypeOf(ResumePayload{}), reflect.TypeOf(ResumeReport{}), reflect.TypeOf(StorePayload{}),
		reflect.TypeOf(StoreReport{}), reflect.TypeOf(AsyncResultPayload{}), reflect.TypeOf(DeliveryIntent{}),
		reflect.TypeOf(StepCommitRequest{}), reflect.TypeOf(StepCommitResponse{}), reflect.TypeOf(StepOutcome{}),
		reflect.TypeOf(StepCalls{}), reflect.TypeOf(StepFinal{}), reflect.TypeOf(StepParked{}),
		reflect.TypeOf(StepFailed{}), reflect.TypeOf(CallCommitItem{}), reflect.TypeOf(LLMMessage{}),
		reflect.TypeOf(LLMToolCall{}), reflect.TypeOf(ContextRequest{}), reflect.TypeOf(StepOpenRequest{}),
		reflect.TypeOf(WakePayload{}), reflect.TypeOf(Trigger{}),
	} {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if f.Name == "Judgment" || strings.Contains(f.Name, "LocalJudgment") ||
				typeMentions(f.Type, viewType) || typeMentions(f.Type, basisType) {
				t.Fatalf("%s.%s 不得携带本地判断投影（非只读响应结构）", typ.Name(), f.Name)
			}
		}
	}
}

func exprMentions(e ast.Expr, name string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

func TestLocalJudgmentProjectionOnlyOnTwoResponses(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(cwd)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	viewUsers := map[string]bool{}
	basisUsers := map[string]bool{}
	judgmentFields := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(cwd, e.Name()), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gen.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				if ts.Name.Name == "LocalJudgmentPayload" {
					t.Fatal("PA-03 的 LocalJudgmentPayload 不得复活")
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				for _, field := range st.Fields.List {
					names := field.Names
					if len(names) == 0 {
						names = []*ast.Ident{ast.NewIdent("(embedded)")}
					}
					for _, name := range names {
						key := ts.Name.Name + "." + name.Name
						if name.Name == "Judgment" {
							judgmentFields[key] = true
						}
						if exprMentions(field.Type, "LocalJudgmentView") {
							viewUsers[key] = true
						}
						if exprMentions(field.Type, "LocalJudgmentBasis") {
							basisUsers[key] = true
						}
					}
				}
			}
		}
	}
	wantViewUsers := map[string]bool{"StepOpenResponse.Judgment": true, "ContextResponse.Judgment": true}
	if !reflect.DeepEqual(viewUsers, wantViewUsers) {
		t.Fatalf("LocalJudgmentView 只能出现在两个只读回执字段，实际=%v", viewUsers)
	}
	wantJudgmentFields := map[string]bool{"StepOpenResponse.Judgment": true, "ContextResponse.Judgment": true}
	if !reflect.DeepEqual(judgmentFields, wantJudgmentFields) {
		t.Fatalf("名为 Judgment 的字段只能出现在两个只读回执，实际=%v", judgmentFields)
	}
	wantBasisUsers := map[string]bool{"LocalJudgmentView.Basis": true}
	if !reflect.DeepEqual(basisUsers, wantBasisUsers) {
		t.Fatalf("LocalJudgmentBasis 只能出现在 LocalJudgmentView.Basis，实际=%v", basisUsers)
	}
}
