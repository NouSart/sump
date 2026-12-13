package tests

// 严格模式测试夹具：一个设置中心 + 它认识的测试身份。
//
// 注册鉴权的默认值已经是 strict（见 src/settings-center/server/server.go 的
// DefaultAuthMode）：register 要出示该名字的注册令牌与验签公钥，每条连接还要用
// 对应私钥签 hello.auth，且帧的 from.id 必须等于连接身份
// （见 server/hello_auth.go 与 native.go 的 guardHandler）。夹具把这三件事收在一处：
//
//   - 用 bootstrap 为声明的名字生成令牌清单（中心启动时读同一份）：名字必须先声明，
//     清单只在启动时读一次；
//   - 每个名字一把测试密钥（同名复用：重连 / 重注册仍是同一个身份）；
//   - dialCenter 自动给连接装签名器，登记载荷自动补令牌与公钥（fillRegister）。
//
// 用例只管「以某个名字注册 / 调用」，身份细节不用重复。仍然允许用例显式给出
// 令牌 / 公钥或自己的签名器（负面用例要冒充身份），夹具只填空着的字段。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/bootstrap"
	"github.com/NouSart/sump/settings-center/server"
	"github.com/NouSart/sump/spv2"
)

// helloNonceBytes 是 hello.auth.nonce 的随机字节数（协议规定 16 字节的 base64url）。
const helloNonceBytes = 16

// centerHarness 是 strict 设置中心 + 测试身份集合。
type centerHarness struct {
	*server.Server

	res     bootstrap.Result
	dir     string
	keyPath string // 中心自己的 Ed25519 私钥种子文件（管理令牌由它签发）

	mu  sync.Mutex
	ids map[string]*centerTestID
}

// centerTestID 是一个测试身份（32 字节种子 + base64url 公钥）。
type centerTestID struct {
	seed []byte
	pub  string
}

// harnessByURL 让 dialCenter 认出「这条连接连的是夹具中心」：strict 下要装签名器。
var harnessByURL sync.Map // url → *centerHarness

// connIDs 记下每条测试连接的身份名：strict 下 callCenter 的 from.id 必须等于它。
var connIDs sync.Map // *spv2.Client → *connID

// connID 是一条连接与其身份名 / 夹具的绑定。
type connID struct {
	h    *centerHarness
	mu   sync.Mutex
	name string // hello 时由签名器写入（= 首帧 from.id）
}

// name 返回这次连接的身份名（hello 之前为空）。
func (c *connID) nameOf() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.name
}

// startCenter 起一个 strict 设置中心：names 里的名字会预先拿到注册令牌。
func startCenter(t *testing.T, names ...string) *centerHarness {
	t.Helper()
	return startCenterOpts(t, log.New(io.Discard, "", 0), nil, names...)
}

// startCenterLog 同 startCenter，但用给定 logger（要断言启动 / 下发日志的用例用）。
func startCenterLog(t *testing.T, logger *log.Logger, names ...string) *centerHarness {
	t.Helper()
	return startCenterOpts(t, logger, nil, names...)
}

// startCenterOpts 同 startCenter，并允许调用方补 / 改配置（SettingsPath 等）。
func startCenterOpts(t *testing.T, logger *log.Logger, tune func(*server.Config), names ...string) *centerHarness {
	t.Helper()
	dir := t.TempDir()
	// 夹具把设置中心登记为门户：管理令牌由中心自己的密钥签发（adminToken），而
	// set_setting / reset_setting 只认门户签发的 admin 令牌。中心不在 names 里也补进去——
	// 它的门户标记要写进引导清单，中心启动后才会把自己的名片标成 portal。
	services := append([]string{"settings-center"}, names...)
	res, err := bootstrap.Ensure(bootstrap.Options{
		DataDir: dir, Services: services,
		Portals: []string{"settings-center"}, PortalSet: true,
	})
	if err != nil {
		t.Fatalf("生成引导材料失败: %v", err)
	}
	cfg := server.Config{
		Addr:           "127.0.0.1:0",
		SettingsPath:   filepath.Join(dir, "settings.json"),
		AuthMode:       server.AuthModeStrict,
		EnrollmentPath: res.ManifestPath,
		KeyFile:        filepath.Join(dir, "keys", "settings-center.key"),
	}
	if tune != nil {
		tune(&cfg)
	}
	s, err := server.Start(cfg, logger)
	if err != nil {
		t.Fatalf("启动 strict 设置中心失败: %v", err)
	}
	t.Cleanup(func() { _ = s.Shutdown() })
	h := &centerHarness{Server: s, res: res, dir: dir, keyPath: cfg.KeyFile, ids: map[string]*centerTestID{}}
	harnessByURL.Store("ws://"+s.Addr()+"/spv2", h)
	return h
}

// identity 返回名字的测试身份（首次用到时生成，同名复用）。
func (h *centerHarness) identity(name string) *centerTestID {
	h.mu.Lock()
	defer h.mu.Unlock()
	if id, ok := h.ids[name]; ok {
		return id
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(fmt.Sprintf("生成 %q 的测试身份失败: %v", name, err))
	}
	id := &centerTestID{seed: priv.Seed(), pub: base64.RawURLEncoding.EncodeToString(pub)}
	h.ids[name] = id
	return id
}

// token 读名字的注册令牌明文（没在 startCenter 里声明的名字直接失败）。
func (h *centerHarness) token(t *testing.T, name string) string {
	t.Helper()
	path, ok := h.res.TokenPaths[name]
	if !ok {
		t.Fatalf("名字 %q 没有登记进引导清单：在 startCenter(t, ...) 里声明它", name)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %q 的注册令牌文件 %s 失败: %v", name, path, err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		t.Fatalf("%q 的注册令牌文件 %s 为空", name, path)
	}
	return token
}

// signerOption 返回这条连接用的 hello 签名器：按首帧 from.id 取该名字的密钥签名，
// 并把身份名记进 ci（callCenter 据此让 from.id 与连接身份一致）。
func (h *centerHarness) signerOption(ci *connID) spv2.ClientOption {
	return spv2.WithHelloAuthSigner(func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		name := req.Actor.ID
		if name == "" {
			return nil, fmt.Errorf("strict 下 hello 需要 actor 名（取首帧 from.id），收到空")
		}
		id := h.identity(name)
		nonceRaw := make([]byte, helloNonceBytes)
		if _, err := rand.Read(nonceRaw); err != nil {
			return nil, fmt.Errorf("生成 hello nonce 失败: %w", err)
		}
		nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sig := spv2.SignHello(id.seed, name, nonce, ts)
		if sig == "" {
			return nil, fmt.Errorf("hello 签名失败：%q 的种子不是 %d 字节", name, ed25519.SeedSize)
		}
		ci.mu.Lock()
		ci.name = name
		ci.mu.Unlock()
		return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: sig}, nil
	})
}

// fillRegister 给登记载荷补上该名字的注册令牌与验签公钥（strict 必需）。
//
// 只填**空着**的字段：用例显式给了（哪怕是故意错的值）就不动；
// 连接不是夹具中心起的（off 模式用例）也原样不动。
func fillRegister(t *testing.T, c *spv2.Client, p *protocol.RegisterPayload) {
	t.Helper()
	v, ok := connIDs.Load(c)
	if !ok {
		return
	}
	ci := v.(*connID)
	if p.EnrollToken == "" {
		p.EnrollToken = ci.h.token(t, p.Name)
	}
	if p.Pubkey == "" {
		p.Pubkey = ci.h.identity(p.Name).pub
	}
}
