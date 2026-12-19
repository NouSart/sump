package l1check

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestE10ResultSurfaceOnlyAllowedFields(t *testing.T) {
	wantFields := []string{
		"Conclusion",
		"BaselineCreationFiletimeRaw",
		"ObservedCreationFiletimeRaw",
		"ObservedExitTimeFiletimeRaw",
		"OpenLastErrorRaw",
		"TimesLastErrorRaw",
		"WaitRaw",
		"WaitLastErrorRaw",
		"SameAccountWindowsPrecondition",
		"QueriedAt",
	}
	rt := reflect.TypeOf(Result{})
	var got []string
	for i := 0; i < rt.NumField(); i++ {
		got = append(got, rt.Field(i).Name)
	}
	sort.Strings(got)
	want := append([]string(nil), wantFields...)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("L1 Result 字段集合变了: got=%v want=%v", got, want)
	}
	for _, name := range got {
		lower := strings.ToLower(name)
		for _, forbidden := range []string{"exitcode", "descendant", "job", "terminat", "reason", "label"} {
			if strings.Contains(lower, forbidden) {
				t.Fatalf("L1 Result 不应含字段 %s（命中 %q）", name, forbidden)
			}
		}
	}

	res := Result{
		Conclusion:                     ConclusionOriginalExitedAtQuery,
		BaselineCreationFiletimeRaw:    FiletimeRaw(0xFFFFFFFFFFFFFFFE),
		ObservedCreationFiletimeRaw:    FiletimeRaw(0x8000000000000001),
		ObservedExitTimeFiletimeRaw:    FiletimeRaw(0x01DC5B8C99999999),
		OpenLastErrorRaw:               0,
		TimesLastErrorRaw:              0,
		WaitRaw:                        waitObject0,
		WaitLastErrorRaw:               0,
		SameAccountWindowsPrecondition: true,
		QueriedAt:                      fakeNow,
	}
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	wantKeys := []string{
		"conclusion",
		"baseline_creation_filetime_raw",
		"observed_creation_filetime_raw",
		"observed_exit_time_filetime_raw",
		"open_last_error_raw",
		"times_last_error_raw",
		"wait_raw",
		"wait_last_error_raw",
		"same_account_windows_precondition",
		"queried_at",
	}
	if len(raw) != len(wantKeys) {
		t.Fatalf("JSON 字段数=%d want=%d: %s", len(raw), len(wantKeys), data)
	}
	for _, k := range wantKeys {
		if _, ok := raw[k]; !ok {
			t.Fatalf("JSON 缺字段 %s: %s", k, data)
		}
	}
	if strings.Contains(string(data), "exit_code") || strings.Contains(string(data), "259") {
		t.Fatalf("L1 JSON 不应出现退出码: %s", data)
	}
	var back Result
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("Result 反序列化失败: %v", err)
	}
	if back.Conclusion != res.Conclusion ||
		back.BaselineCreationFiletimeRaw != res.BaselineCreationFiletimeRaw ||
		back.ObservedCreationFiletimeRaw != res.ObservedCreationFiletimeRaw ||
		back.ObservedExitTimeFiletimeRaw != res.ObservedExitTimeFiletimeRaw ||
		back.OpenLastErrorRaw != res.OpenLastErrorRaw ||
		back.TimesLastErrorRaw != res.TimesLastErrorRaw ||
		back.WaitRaw != res.WaitRaw ||
		back.WaitLastErrorRaw != res.WaitLastErrorRaw ||
		back.SameAccountWindowsPrecondition != res.SameAccountWindowsPrecondition ||
		!back.QueriedAt.Equal(res.QueriedAt) {
		t.Fatalf("JSON 往返不一致: got=%+v want=%+v", back, res)
	}
}

func TestFiletimeRawHexEncoding(t *testing.T) {
	cases := []uint64{0, 1, 0x01DC5B8C12345679, 0x8000000000000001, 0xFFFFFFFFFFFFFFFE}
	for _, v := range cases {
		ft := FiletimeRaw(v)
		data, err := json.Marshal(ft)
		if err != nil {
			t.Fatalf("序列化 %#x 失败: %v", v, err)
		}
		if got := string(data); got != `"`+ft.String()+`"` {
			t.Fatalf("编码=%s want=%q", got, `"`+ft.String()+`"`)
		}
		var back FiletimeRaw
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatalf("反序列化 %s 失败: %v", data, err)
		}
		if uint64(back) != v {
			t.Fatalf("往返位型变了: got=%#x want=%#x", uint64(back), v)
		}
	}
	for _, bad := range []string{`"zz"`, `"0x"`, `123`, `null`, `"0x1234567890abcdef0"`} {
		var ft FiletimeRaw
		if err := json.Unmarshal([]byte(bad), &ft); err == nil {
			t.Fatalf("非法 FILETIME 输入 %s 应报错", bad)
		}
	}
	if got := FiletimeRaw(0xFFFFFFFFFFFFFFFE).String(); got != "0xfffffffffffffffe" {
		t.Fatalf("String()=%q", got)
	}
}

func TestE10ProductionSourceHasNoExitCodeOrTerminationOrL2Reads(t *testing.T) {
	forbidden := []string{
		"GetExitCodeProcess",
		"TerminateProcess",
		"TerminateJobObject",
		"process_readings",
		"exit_code",
		"ExitCode",
		"STILL_ACTIVE",
		"259",
	}
	scanned := 0
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		text := string(data)
		for _, tok := range forbidden {
			if strings.Contains(text, tok) {
				t.Errorf("%s 出现禁止符号 %q：L1 生产代码不得读取退出码、终止进程或读取 L2 读数表", path, tok)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("扫描生产源码失败: %v", err)
	}
	if scanned == 0 {
		t.Fatal("未扫描到任何生产 Go 文件，门禁空转")
	}
	t.Logf("E10 生产源码扫描: files=%d forbidden_tokens=%d hits=0", scanned, len(forbidden))
}

func TestE10MechanismInferenceRequiresConditionsAndCarriesLabel(t *testing.T) {
	base := Baseline{
		BaselineID:          "base-job",
		PID:                 4321,
		CreationFiletimeRaw: 0x01DC5B8C12345679,
		JobMemberRecorded:   true,
	}
	inf, ok := InferKillOnJobClose(base, true)
	if !ok {
		t.Fatal("基线已记录入 Job 且持有者不在时应输出机制推论")
	}
	if inf.Label != "mechanism_inference" || MechanismInferenceLabel != "mechanism_inference" {
		t.Fatalf("机制推论标签不符: %q", inf.Label)
	}
	if inf.Mechanism != "kill_on_job_close" || KillOnJobCloseMechanismName != "kill_on_job_close" {
		t.Fatalf("机制名不符: %q", inf.Mechanism)
	}
	for _, phrase := range []string{"机制推论", "KILL_ON_JOB_CLOSE", "持有者已不在", "推定", "不是事后从内核查到"} {
		if !strings.Contains(inf.Statement, phrase) {
			t.Fatalf("推论文案缺关键限定 %q: %s", phrase, inf.Statement)
		}
	}
	t.Logf("E10 机制推论（条件满足）: %+v", inf)

	if inf, ok := InferKillOnJobClose(base, false); ok || inf != (MechanismInference{}) {
		t.Fatalf("持有者是否不在未证实/为假时不得输出推论: ok=%v inf=%+v", ok, inf)
	}
	notMember := base
	notMember.JobMemberRecorded = false
	if inf, ok := InferKillOnJobClose(notMember, true); ok || inf != (MechanismInference{}) {
		t.Fatalf("基线未记录入 Job 时不得输出推论: ok=%v inf=%+v", ok, inf)
	}
	if inf, ok := InferKillOnJobClose(notMember, false); ok || inf != (MechanismInference{}) {
		t.Fatalf("两条件均不满足时不得输出推论: ok=%v inf=%+v", ok, inf)
	}
	invalidCases := []Baseline{
		{},
		{BaselineID: "", PID: 4321, CreationFiletimeRaw: 1, JobMemberRecorded: true},
		{BaselineID: "b", PID: 0, CreationFiletimeRaw: 1, JobMemberRecorded: true},
		{BaselineID: "b", PID: 4321, CreationFiletimeRaw: 0, JobMemberRecorded: true},
	}
	for _, b := range invalidCases {
		if inf, ok := InferKillOnJobClose(b, true); ok || inf != (MechanismInference{}) {
			t.Fatalf("基线非法时不得输出推论: b=%+v ok=%v inf=%+v", b, ok, inf)
		}
	}

	rt := reflect.TypeOf(Result{})
	for i := 0; i < rt.NumField(); i++ {
		if strings.Contains(strings.ToLower(rt.Field(i).Name), "inference") || strings.Contains(strings.ToLower(rt.Field(i).Name), "mechanism") {
			t.Fatalf("机制推论不得进入 L1 Result 字段: %s", rt.Field(i).Name)
		}
	}
	infData, err := json.Marshal(inf)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(infData), `"label":"mechanism_inference"`) {
		t.Fatalf("机制推论 JSON 必须带标签: %s", infData)
	}
}
