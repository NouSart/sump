package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

type closedOutput struct{}

func (closedOutput) Write([]byte) (int, error) {
	return 0, errors.New("私有路径")
}

func TestTraceCLI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "会话 #%20.db")
	const id = "work-private"
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.EnsureWork(t.Context(), spv2.Work{
		ID: id, Root: id, Class: spv2.ClassRequest, Status: spv2.WorkRunning,
		Owner: spv2.HumanRef("owner-private"), Agent: spv2.AgentRef("agent-private"),
		Entry: spv2.ServiceRef("entry-private"), Goal: "goal-private",
	}); err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	args := []string{"-db", path, "-work", id}
	var buf bytes.Buffer
	if err = trace(t.Context(), args, &buf); err != nil {
		t.Fatal(err)
	}
	var got store.WorkTrace
	if err = json.Unmarshal(buf.Bytes(), &got); err != nil || got.Status != spv2.WorkRunning || got.Work != "W1" ||
		got.Agent == got.Entry || got.Calls == nil || len(got.Calls) != 0 || strings.Contains(buf.String(), "private") {
		t.Fatalf("空工作应返回脱敏的状态与空列表: %v", err)
	}
	if err := trace(t.Context(), args, closedOutput{}); err == nil || strings.Contains(err.Error(), "私有路径") {
		t.Fatal("输出失败应报错，且不泄露本机路径")
	}
	for _, bad := range [][]string{nil, {"-work", id}, {"-db", path}, {"-db", path, "-work", "missing-private"}, {"-db", path, "-work", " "}, append(args, "unexpected-private"), {"-db", filepath.Join(dir, "absent"), "-work", id}} {
		buf.Reset()
		err := trace(t.Context(), bad, &buf)
		if err == nil || buf.Len() != 0 || strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "private") {
			t.Fatalf("错误输入应无输出、不回显原参数: %v", err)
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatal("只读命令不应生成附属文件")
	}
}
