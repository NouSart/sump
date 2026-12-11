// rename 占用竞态的回归测试（Windows 语义）。
//
// 背景：Go 在 Windows 上打开的文件不带 FILE_SHARE_DELETE，目标被任何进程
// （杀毒 / 索引器 / 其他程序）打开时，MoveFileEx(MOVEFILE_REPLACE_EXISTING)
// 返回 ACCESS_DENIED。replaceFile 必须对瞬态占用做有界重试，占用超时则如实
// 报错且原文不动；临时名必须每次唯一，跨实例并发写不互相破坏。
package store

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// 目标被外部句柄短暂持有（150ms 后释放）：Overwrite 应靠重试成功，而不是直接失败。
// 150ms 远小于 2s 重试上限；即使机器慢到首次 rename 发生在释放之后，本用例也只是
// 退化为普通覆盖，不会误报。
func TestOverwriteRetriesWhileTargetBrieflyOccupied(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("POSIX 的 rename 覆盖不受已打开句柄影响，此语义仅 Windows 存在")
	}
	s := openTemp(t)
	original := []byte("原始内容")
	id, err := s.Save(original, "a.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.dir, id)
	h, err := os.Open(path) // 模拟外部占用者：无 FILE_SHARE_DELETE
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = h.Close()
		close(released)
	}()

	updated := []byte("新内容")
	if err := s.Overwrite(id, updated); err != nil {
		<-released
		t.Fatalf("瞬态占用（150ms 后释放）应通过重试覆盖成功，实际失败: %v", err)
	}
	<-released
	got, meta, err := s.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, updated) || meta.Size != int64(len(updated)) {
		t.Fatalf("覆盖结果不符: got=%q meta=%+v", got, meta)
	}
}

// 占用超过重试上限：必须如实报出可读错误（不吞错），原文与元数据保持原样，
// 且不留下临时文件。持握句柄贯穿整个 Overwrite 调用，确定性触发重试耗尽。
func TestOverwriteReportsErrorWhenOccupancyOutlastsRetries(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("POSIX 的 rename 覆盖不受已打开句柄影响，此语义仅 Windows 存在")
	}
	s := openTemp(t)
	original := []byte("原始内容")
	id, err := s.Save(original, "a.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.dir, id)
	h, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	err = s.Overwrite(id, []byte("新内容"))
	if err == nil {
		t.Fatal("目标被持续占用时 Overwrite 应报错，不能假装成功")
	}
	if !strings.Contains(err.Error(), "覆盖文件") || !strings.Contains(err.Error(), "占用") {
		t.Fatalf("错误应说明覆盖哪个文件、因占用失败，实际: %v", err)
	}
	got, meta, err := s.Load(id)
	if err != nil {
		t.Fatalf("失败后 Load: %v", err)
	}
	if !bytes.Equal(got, original) || meta.Size != int64(len(original)) {
		t.Fatalf("报错后原文必须不动: got=%q meta=%+v", got, meta)
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("失败路径应清理临时文件，残留 %s", e.Name())
		}
	}
}

// 两个 Store 实例共享同一数据目录并发覆盖同一文件：临时名必须每次唯一，
// 否则会互相截断对方的临时文件，把半截内容 rename 成权威副本。
// （单进程单实例是部署约定，但 store API 不禁止多实例；唯一临时名让这种
// 用法至少不会损坏数据。跨实例的「元数据+二进制」原子性不在本用例断言范围。）
func TestConcurrentOverwriteAcrossStoreInstancesKeepsBlobIntact(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "meta", "files.db")
	blobs := filepath.Join(dir, "blobs")
	s1, err := Open(dbPath, blobs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s1.Close() })
	s2, err := Open(dbPath, blobs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s2.Close() })

	x := bytes.Repeat([]byte("X"), 256<<10)
	y := bytes.Repeat([]byte("Y"), 384<<10)
	id, err := s1.Save(x, "race.bin", "application/octet-stream")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blobs, id)

	for round := 0; round < 10; round++ {
		var wg sync.WaitGroup
		errCh := make(chan error, 2)
		for _, pair := range []struct {
			s    *Store
			data []byte
		}{{s1, x}, {s2, y}} {
			wg.Add(1)
			go func(s *Store, data []byte) {
				defer wg.Done()
				if err := s.Overwrite(id, data); err != nil {
					errCh <- err
				}
			}(pair.s, pair.data)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("第 %d 轮并发覆盖报错: %v", round, err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, x) && !bytes.Equal(got, y) {
			t.Fatalf("第 %d 轮读到被破坏的内容: len=%d（应为 %d 或 %d）", round, len(got), len(x), len(y))
		}
	}
}
