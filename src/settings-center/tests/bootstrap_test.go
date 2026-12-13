package tests

// 引导材料：幂等（跑两次结果一致、不覆盖）、追加新服务名、清单只存哈希、
// 半损坏状态的补齐（缺清单 / 缺令牌文件 / 两边对不上）。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NouSart/sump/settings-center/bootstrap"
)

// readFileString 读文件内容（测试辅助）。
func readFileString(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", path, err)
	}
	return string(raw)
}

// loadManifestJSON 直接读清单原文（不经过 bootstrap 的校验），用于断言"没有明文令牌"。
func loadManifestJSON(t *testing.T, path string) bootstrap.Manifest {
	t.Helper()
	var m bootstrap.Manifest
	if err := json.Unmarshal([]byte(readFileString(t, path)), &m); err != nil {
		t.Fatalf("清单不是合法的 JSON 对象: %v", err)
	}
	return m
}

// TestBootstrapIdempotent：跑两次结果一致；第二次不新建、不覆盖任何文件。
func TestBootstrapIdempotent(t *testing.T) {
	dir := t.TempDir()
	opts := bootstrap.Options{DataDir: dir, Services: []string{"alpha", "beta"}}

	first, err := bootstrap.Ensure(opts)
	if err != nil {
		t.Fatalf("首次引导失败: %v", err)
	}
	if got := len(first.Created); got != 2 {
		t.Fatalf("首次应新建 2 个服务令牌，实际 %d（%+v）", got, first)
	}
	if !first.OwnerCreated {
		t.Fatalf("首次应生成主人令牌: %+v", first)
	}
	manifestBefore := readFileString(t, first.ManifestPath)
	tokenBefore := readFileString(t, first.TokenPaths["alpha"])
	ownerBefore := readFileString(t, first.OwnerTokenPath)

	second, err := bootstrap.Ensure(opts)
	if err != nil {
		t.Fatalf("第二次引导失败: %v", err)
	}
	if len(second.Created) != 0 || len(second.Regenerated) != 0 || len(second.Recovered) != 0 {
		t.Fatalf("第二次不应新建 / 补写任何令牌: %+v", second)
	}
	if len(second.Reused) != 2 {
		t.Fatalf("第二次应复用 2 个服务令牌，实际 %+v", second.Reused)
	}
	if second.OwnerCreated {
		t.Fatal("第二次不应覆盖主人令牌")
	}
	if got := readFileString(t, second.ManifestPath); got != manifestBefore {
		t.Fatalf("清单被改写了:\n第一次: %s\n第二次: %s", manifestBefore, got)
	}
	if got := readFileString(t, second.TokenPaths["alpha"]); got != tokenBefore {
		t.Fatalf("令牌文件被改写了: %q -> %q", tokenBefore, got)
	}
	if got := readFileString(t, second.OwnerTokenPath); got != ownerBefore {
		t.Fatalf("主人令牌被改写了: %q -> %q", ownerBefore, got)
	}
}

// TestBootstrapManifestStoresHashesOnly：清单里是 SHA-256，不是明文令牌。
func TestBootstrapManifestStoresHashesOnly(t *testing.T) {
	dir := t.TempDir()
	res, err := bootstrap.Ensure(bootstrap.Options{DataDir: dir, Services: []string{"gamma"}})
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(readFileString(t, res.TokenPaths["gamma"]))
	manifest := loadManifestJSON(t, res.ManifestPath)
	got, ok := manifest["gamma"]
	if !ok {
		t.Fatalf("清单里没有 gamma: %+v", manifest)
	}
	if got.Hash != bootstrap.HashToken(token) {
		t.Fatalf("清单哈希与令牌文件不符: %q != %q", got.Hash, bootstrap.HashToken(token))
	}
	if got.Hash == token {
		t.Fatal("清单里出现了明文令牌")
	}
	owner := strings.TrimSpace(readFileString(t, res.OwnerTokenPath))
	if owner == "" || owner == token {
		t.Fatalf("主人令牌应为独立的非空值: %q", owner)
	}
}

// TestBootstrapKeepsRegisteredAndAppends：已登记的服务名保留，新名字追加，旧令牌不变。
func TestBootstrapKeepsRegisteredAndAppends(t *testing.T) {
	dir := t.TempDir()
	first, err := bootstrap.Ensure(bootstrap.Options{DataDir: dir, Services: []string{"alpha", "beta"}})
	if err != nil {
		t.Fatal(err)
	}
	alphaBefore := readFileString(t, first.TokenPaths["alpha"])

	second, err := bootstrap.Ensure(bootstrap.Options{DataDir: dir, Services: []string{"beta", "gamma"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Created) != 1 || second.Created[0] != "gamma" {
		t.Fatalf("只应新建 gamma，实际 %+v", second.Created)
	}
	if got := readFileString(t, second.TokenPaths["alpha"]); got != alphaBefore {
		t.Fatal("未出现在本次 -services 里的已登记服务不应被改动")
	}
	manifest := loadManifestJSON(t, second.ManifestPath)
	if len(manifest) != 3 {
		t.Fatalf("清单应保留 alpha/beta 并追加 gamma，实际 %+v", manifest)
	}
	for _, name := range []string{"alpha", "beta", "gamma"} {
		if _, ok := manifest[name]; !ok {
			t.Fatalf("清单缺少 %s: %+v", name, manifest)
		}
	}
}

// TestBootstrapRepairsHalfStates：清单丢了按令牌文件补登；令牌文件丢了重发并更新该条哈希；
// 两边对不上直接报错（不猜哪边算数）。
func TestBootstrapRepairsHalfStates(t *testing.T) {
	dir := t.TempDir()
	opts := bootstrap.Options{DataDir: dir, Services: []string{"alpha", "beta"}}
	first, err := bootstrap.Ensure(opts)
	if err != nil {
		t.Fatal(err)
	}
	alphaToken := readFileString(t, first.TokenPaths["alpha"])

	// 清单丢了：按令牌文件补登，令牌内容不动。
	if err := os.Remove(first.ManifestPath); err != nil {
		t.Fatal(err)
	}
	recovered, err := bootstrap.Ensure(opts)
	if err != nil {
		t.Fatalf("缺清单时应能补登: %v", err)
	}
	if len(recovered.Recovered) != 2 {
		t.Fatalf("应补登 2 个服务，实际 %+v", recovered.Recovered)
	}
	if got := readFileString(t, recovered.TokenPaths["alpha"]); got != alphaToken {
		t.Fatal("补登不应重发令牌")
	}

	// 令牌文件丢了：明文不可恢复 → 重发一个并更新该条哈希。
	betaBefore := readFileString(t, recovered.TokenPaths["beta"])
	if err := os.Remove(recovered.TokenPaths["beta"]); err != nil {
		t.Fatal(err)
	}
	regenerated, err := bootstrap.Ensure(opts)
	if err != nil {
		t.Fatalf("缺令牌文件时应能重发: %v", err)
	}
	if len(regenerated.Regenerated) != 1 || regenerated.Regenerated[0] != "beta" {
		t.Fatalf("应重发 beta，实际 %+v", regenerated.Regenerated)
	}
	betaToken := strings.TrimSpace(readFileString(t, regenerated.TokenPaths["beta"]))
	if betaToken == strings.TrimSpace(betaBefore) {
		t.Fatal("重发后令牌应变化")
	}
	if got := loadManifestJSON(t, regenerated.ManifestPath)["beta"].Hash; got != bootstrap.HashToken(betaToken) {
		t.Fatal("重发后清单哈希应跟着更新")
	}

	// 两边对不上：明确报错。
	if err := os.WriteFile(regenerated.TokenPaths["alpha"], []byte("tampered\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrap.Ensure(opts); err == nil {
		t.Fatal("令牌文件与清单哈希不符时应报错，而不是猜一边算数")
	}
}

// TestBootstrapPortalMarks：门户标记随 -portal 落进清单，幂等；不传 -portal 时沿用已有标记；
// 显式传了就以最新一次为准（未列出的名字标为非门户）。
func TestBootstrapPortalMarks(t *testing.T) {
	dir := t.TempDir()
	// 首次：alpha 门户、beta 非门户（未列出）。
	first, err := bootstrap.Ensure(bootstrap.Options{
		DataDir: dir, Services: []string{"alpha", "beta"},
		Portals: []string{"alpha"}, PortalSet: true,
	})
	if err != nil {
		t.Fatalf("首次引导失败: %v", err)
	}
	if !first.PortalsWritten {
		t.Fatal("显式传了 -portal，结果应标记为已重写")
	}
	if got := strings.Join(first.Portals, ","); got != "alpha" {
		t.Fatalf("首次门户应为 alpha，实际 %q", got)
	}
	manifest := loadManifestJSON(t, first.ManifestPath)
	if !manifest["alpha"].Portal || manifest["beta"].Portal {
		t.Fatalf("清单门户标记不对: %+v", manifest)
	}
	before := readFileString(t, first.ManifestPath)

	// 第二次：不传 -portal（PortalSet=false）→ 沿用清单标记，文件逐字节不变（幂等）。
	second, err := bootstrap.Ensure(bootstrap.Options{DataDir: dir, Services: []string{"alpha", "beta"}})
	if err != nil {
		t.Fatalf("第二次引导失败: %v", err)
	}
	if second.PortalsWritten {
		t.Fatal("没传 -portal 不应重写门户标记")
	}
	if got := strings.Join(second.Portals, ","); got != "alpha" {
		t.Fatalf("未传 -portal 时应沿用 alpha，实际 %q", got)
	}
	if got := readFileString(t, second.ManifestPath); got != before {
		t.Fatalf("未传 -portal 的重复执行不应改写清单:\n第一次: %s\n第二次: %s", before, got)
	}

	// 第三次：显式改口 → beta 成为门户、alpha 退回非门户（以最新一次为准）。
	third, err := bootstrap.Ensure(bootstrap.Options{
		DataDir: dir, Services: []string{"alpha", "beta"},
		Portals: []string{"beta"}, PortalSet: true,
	})
	if err != nil {
		t.Fatalf("第三次引导失败: %v", err)
	}
	if got := strings.Join(third.Portals, ","); got != "beta" {
		t.Fatalf("最新一次应以 beta 为准，实际 %q", got)
	}
	manifest = loadManifestJSON(t, third.ManifestPath)
	if manifest["alpha"].Portal || !manifest["beta"].Portal {
		t.Fatalf("重写后的门户标记不对: %+v", manifest)
	}
	if got, want := manifest["beta"].Hash, loadManifestJSON(t, first.ManifestPath)["beta"].Hash; got != want {
		t.Fatalf("重写门户标记不应改动令牌哈希: %q != %q", got, want)
	}

	// 未登记的名字：不生效，但如实回报。
	fourth, err := bootstrap.Ensure(bootstrap.Options{
		DataDir: dir, Services: []string{"alpha", "beta"},
		Portals: []string{"beta", "typo-name"}, PortalSet: true,
	})
	if err != nil {
		t.Fatalf("第四次引导失败: %v", err)
	}
	if got := strings.Join(fourth.UnknownPortals, ","); got != "typo-name" {
		t.Fatalf("不在清单里的门户名应被回报，实际 %q", got)
	}
}

// TestBootstrapReadsLegacyManifest：旧格式（名字 → 哈希字符串）仍能读入，按非门户处理。
func TestBootstrapReadsLegacyManifest(t *testing.T) {
	dir := t.TempDir()
	path := bootstrap.ManifestPath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	hash := bootstrap.HashToken("legacy-token")
	if err := os.WriteFile(path, []byte(`{"alpha":"`+hash+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := bootstrap.LoadManifest(path)
	if err != nil {
		t.Fatalf("旧格式清单应能读入: %v", err)
	}
	if got := m["alpha"].Hash; got != hash {
		t.Fatalf("旧格式哈希读错: %q != %q", got, hash)
	}
	if m["alpha"].Portal {
		t.Fatal("旧格式没有门户信息，不能凭空当成门户")
	}
}

// TestBootstrapRejectsUnknownMode / 清单形状校验：不是 64 位十六进制就报错。
func TestBootstrapRejectsMalformedManifest(t *testing.T) {
	dir := t.TempDir()
	path := bootstrap.ManifestPath(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"alpha":"not-a-hash"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrap.Ensure(bootstrap.Options{DataDir: dir, Services: []string{"alpha"}}); err == nil {
		t.Fatal("清单里的非法哈希应被拒绝")
	}
}
