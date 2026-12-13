package tests

// M7 总测试：设置热链（真进程）——受理回执不等待送达、下发结果以 settings 事件回传、
// 行为即时生效、进程重启自动重注册并全量对齐、重置回落预设。

import (
	"context"
	"encoding/base64"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// settingsRecorder 收集观察者连接上的 settings 事件。
type settingsRecorder struct {
	mu     sync.Mutex
	events []protocol.SettingsEventPayload
}

func (r *settingsRecorder) onEvent(f spv2.Frame) {
	if f.Type != spv2.TypeEvent || f.Method != protocol.TypeSettings {
		return
	}
	var p protocol.SettingsEventPayload
	if err := f.DecodeBody(&p); err != nil {
		return
	}
	r.mu.Lock()
	r.events = append(r.events, p)
	r.mu.Unlock()
}

// wait 等待至少 n 条事件并返回快照。
func (r *settingsRecorder) wait(t *testing.T, n int, timeout time.Duration) []protocol.SettingsEventPayload {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		got := append([]protocol.SettingsEventPayload(nil), r.events...)
		r.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("等待 settings 事件超时（期望 %d 条）", n)
	return nil
}

// waitRosterAddr 等待名册里某服务的名片地址变为 addr（服务重启换端口后用它判定“已重新注册”）。
func waitRosterAddr(t *testing.T, obs *spv2.Client, name, addr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var r protocol.RosterPayload
		rp := callJump(t, obs, "settings-center", "roster", nil, ctx)
		cancel()
		if rp.OK && protocol.DecodeRaw(rp.Data, &r) == nil {
			for _, s := range r.Services {
				if s.Name == name && s.Addr == addr {
					return
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待名册中 %s 的地址变为 %s 超时", name, addr)
}

// saveImage 通过一条已签名的观察者连接向 images 发一次 save，返回原生调用结果
// （严格模式下帧的 from.id = e2e-observer，与连接身份一致）。
func saveImage(t *testing.T, c *spv2.Client, data string) callResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return callJump(t, c, "images", "save", protocol.ImageSavePayload{Data: data, Mime: "image/png"}, ctx)
}

// TestSettingsHotPathE2E：images.max_mb 的设置热链。
//
// 严格模式（第四步 B）：中心与 images 用登记身份启动；设置热链观察者用 s4StrictObserver
// （签名 hello + 注册令牌 + 公钥；中心只把 settings 事件广播给已注册连接），测试客户端
// 以 e2e-observer 的登记身份连接 images。
func TestSettingsHotPathE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "images", "e2e-observer")
	h.Bootstrap(t)

	scBin := h.CenterBinary(t)
	imgBin := buildServiceNamed(t, "github.com/NouSart/sump/images", "sump-images")

	scPort := freePort(t)
	imgPort := freePort(t)
	centerURL := spv2URL(scPort)
	imagesURL := spv2URL(imgPort)

	dir := t.TempDir()
	startProc(t, scBin, append(h.CenterArgs(t),
		"-addr", fmt.Sprintf("127.0.0.1:%d", scPort),
		"-settings", filepath.Join(dir, "settings.json"),
	)...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)
	imgCmd := startProc(t, imgBin, append(h.Args("images"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", imgPort), "-center", centerURL,
		"-db", filepath.Join(dir, "images.db"), "-dir", filepath.Join(dir, "images"))...)
	waitWSReady(t, imagesURL, 60*time.Second)

	// 观察者：以登记身份注册进中心，收集 settings 广播（地址不会被拨号：无声明设置项）。
	obs, rec := s4StrictObserver(t, h)
	h.WaitRosterHas(t, "images", 60*time.Second)
	imgClient := h.DialAs(t, "e2e-observer", imagesURL)

	// 1) set max_mb=1：受理回执立即返回（含新值视图）——不等待服务送达。
	setCtx, setCancel := context.WithTimeout(context.Background(), 30*time.Second)
	rp := h.AdminJump(t, obs, "e2e-observer", "settings-center", "set_setting", protocol.SetSettingPayload{Service: "images", Key: "max_mb", Value: "1"}, setCtx)
	setCancel()
	if !rp.OK {
		t.Fatalf("set_setting 未被受理: %s", rp.Error)
	}
	var res protocol.SettingsResult
	if err := protocol.DecodeRaw(rp.Data, &res); err != nil {
		t.Fatal(err)
	}
	// 回执视图含该服务的全部声明项（7 项：max_mb 普通项 + db/dir/name/addr/center 只读项…
	// 这里只钉被改的那一项，其余项的存在由 images 侧测试负责）
	found := false
	for _, it := range res.Services[0].Settings {
		if it.Key == "max_mb" {
			found = it.Value == "1" && it.Overridden
		}
	}
	if len(res.Services) != 1 || !found {
		t.Fatalf("set_setting 回执视图不符: %+v", res)
	}

	// 2) 下发结果以 settings 事件回传（cause=set_setting，applied）。
	evs := rec.wait(t, 1, 30*time.Second)
	ev := evs[0]
	if ev.Cause != "set_setting" || ev.Service != "images" || len(ev.Results) != 1 || !ev.Results[0].OK || ev.Results[0].Value != "1" {
		t.Fatalf("set_setting 结果事件不符: %+v", ev)
	}

	// 3) 行为即时生效：2MiB 保存被拒（错误含新上限 1048576 字节）。
	big := base64.StdEncoding.EncodeToString(make([]byte, 2<<20))
	if r := saveImage(t, imgClient, big); r.OK || !strings.Contains(r.Error, "1048576") {
		t.Fatalf("超限保存应被拒（含新上限）: %+v", r)
	}

	// 4) 进程重启（新端口）：自动重注册 → 中心全量下发 → 覆盖值仍生效（事件 cause=register）。
	_ = imgCmd.Process.Kill()
	_, _ = imgCmd.Process.Wait()
	imgPort2 := freePort(t)
	imagesURL2 := spv2URL(imgPort2)
	startProc(t, imgBin, append(h.Args("images"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", imgPort2), "-center", centerURL,
		"-db", filepath.Join(dir, "images.db"), "-dir", filepath.Join(dir, "images"))...)
	waitWSReady(t, imagesURL2, 60*time.Second)
	waitRosterAddr(t, obs, "images", imagesURL2, 60*time.Second)
	imgClient2 := h.DialAs(t, "e2e-observer", imagesURL2)

	evs = rec.wait(t, 2, 60*time.Second)
	regEv := evs[1]
	if regEv.Cause != "register" || regEv.Service != "images" || len(regEv.Results) != 1 || !regEv.Results[0].OK || regEv.Results[0].Value != "1" {
		t.Fatalf("重启后全量对齐事件不符: %+v", regEv)
	}
	if r := saveImage(t, imgClient2, big); r.OK || !strings.Contains(r.Error, "1048576") {
		t.Fatalf("重启后覆盖值应仍生效: %+v", r)
	}

	// 5) reset：回落预设（32MB）→ 事件 ok，2MiB 可保存。
	resetCtx, resetCancel := context.WithTimeout(context.Background(), 30*time.Second)
	rp = h.AdminJump(t, obs, "e2e-observer", "settings-center", "reset_setting", protocol.ResetSettingPayload{Service: "images", Key: "max_mb"}, resetCtx)
	resetCancel()
	if !rp.OK {
		t.Fatalf("reset_setting 未被受理: %s", rp.Error)
	}
	evs = rec.wait(t, 3, 30*time.Second)
	resetEv := evs[2]
	if resetEv.Cause != "reset_setting" || len(resetEv.Results) != 1 || !resetEv.Results[0].OK || resetEv.Results[0].Value != "32" {
		t.Fatalf("重置事件不符: %+v", resetEv)
	}
	if r := saveImage(t, imgClient2, big); !r.OK {
		t.Fatalf("重置后 2MiB 应可保存: %s", r.Error)
	}
}

// registerObserver 注册一个“设置热链观察者”：收集 settings 事件，供断言使用
// （名片地址不会被拨号——观察者不声明设置项）。
func registerObserver(t *testing.T, centerURL string) (*spv2.Client, *settingsRecorder) {
	t.Helper()
	rec := &settingsRecorder{}
	c := dialSPV2(t, centerURL, spv2.WithOnEvent(rec.onEvent))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("e2e-settings-observer"), spv2.ServiceRef("settings-center"), "register", protocol.RegisterPayload{
		Name: "e2e-settings-observer", Addr: "ws://127.0.0.1:1/spv2", Description: "设置热链观察者",
	})
	if err != nil {
		t.Fatal(err)
	}
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, call, &roster); err != nil {
		t.Fatal(err)
	}
	return c, rec
}

// waitSaveRejected 轮询保存直到被拒（错误含 want），超时失败。
func waitSaveRejected(t *testing.T, c *spv2.Client, data, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last callResult
	for time.Now().Before(deadline) {
		last = saveImage(t, c, data)
		if !last.OK && strings.Contains(last.Error, want) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待保存被拒（含 %q）超时；最后响应: %+v", want, last)
}

// waitSaveOK 轮询保存直到成功，超时失败。
func waitSaveOK(t *testing.T, c *spv2.Client, data string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last callResult
	for time.Now().Before(deadline) {
		last = saveImage(t, c, data)
		if last.OK {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待保存成功超时；最后响应: %+v", last)
}

// TestSettingsCenterRestartE2E：覆盖值落盘——中心重启后从 settings.json 恢复，
// 服务断线自愈自动重连重注册并与之全量对齐，行为仍被覆盖值约束；reset 后回落预设。
//
// 严格模式（第四步 B）：中心 / images 用登记身份启动；中心重启后观察者重新以
// e2e-observer 的登记身份注册（新中心的待验证 hello 由注册载荷里的公钥完成验签）。
func TestSettingsCenterRestartE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "images", "e2e-observer")
	h.Bootstrap(t)

	scBin := h.CenterBinary(t)
	imgBin := buildServiceNamed(t, "github.com/NouSart/sump/images", "sump-images")

	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")
	scPort := freePort(t)
	centerURL := spv2URL(scPort)
	imgPort := freePort(t)
	imagesURL := spv2URL(imgPort)
	big := base64.StdEncoding.EncodeToString(make([]byte, 2<<20))

	scCmd := startProc(t, scBin, append(h.CenterArgs(t),
		"-addr", fmt.Sprintf("127.0.0.1:%d", scPort),
		"-settings", settingsPath,
	)...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)
	startProc(t, imgBin, append(h.Args("images"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", imgPort), "-center", centerURL,
		"-db", filepath.Join(dir, "images.db"), "-dir", filepath.Join(dir, "images"))...)
	waitWSReady(t, imagesURL, 60*time.Second)

	obs, rec := s4StrictObserver(t, h)
	h.WaitRosterHas(t, "images", 60*time.Second)
	imgClient := h.DialAs(t, "e2e-observer", imagesURL)

	// 写覆盖并确认生效（下发事件 ok）→ 2MiB 保存被拒。
	setCtx, setCancel := context.WithTimeout(context.Background(), 30*time.Second)
	rp := h.AdminJump(t, obs, "e2e-observer", "settings-center", "set_setting", protocol.SetSettingPayload{Service: "images", Key: "max_mb", Value: "1"}, setCtx)
	setCancel()
	if !rp.OK {
		t.Fatalf("set_setting 未被受理: %s", rp.Error)
	}
	evs := rec.wait(t, 1, 30*time.Second)
	if len(evs[0].Results) != 1 || !evs[0].Results[0].OK {
		t.Fatalf("覆盖下发未生效: %+v", evs[0])
	}
	waitSaveRejected(t, imgClient, big, "1048576", 10*time.Second)

	// 重启中心（同一 settings 文件）：覆盖值应从盘恢复。
	_ = scCmd.Process.Kill()
	_, _ = scCmd.Process.Wait()
	startProc(t, scBin, append(h.CenterArgs(t),
		"-addr", fmt.Sprintf("127.0.0.1:%d", scPort),
		"-settings", settingsPath,
	)...)
	waitWSReady(t, centerURL, 60*time.Second)

	// images 断线自愈：重连重注册 → 与中心对齐（推送或拉取）→ 覆盖值仍然生效。
	// 名册要用重启后新建的观察者读（助手在 AttachCenter 时建的那条连接已随旧中心断开）。
	obs2, _ := s4StrictObserver(t, h)
	waitRosterHas(t, obs2, "images", 60*time.Second)
	waitSaveRejected(t, imgClient, big, "1048576", 15*time.Second)

	// reset → 回落预设（32MB）→ 2MiB 可保存。
	resetCtx, resetCancel := context.WithTimeout(context.Background(), 30*time.Second)
	rp = h.AdminJump(t, obs2, "e2e-observer", "settings-center", "reset_setting", protocol.ResetSettingPayload{Service: "images", Key: "max_mb"}, resetCtx)
	resetCancel()
	if !rp.OK {
		t.Fatalf("reset_setting 未被受理: %s", rp.Error)
	}
	waitSaveOK(t, imgClient, big, 15*time.Second)
}
