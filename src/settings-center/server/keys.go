package server

// 设置中心自己的签名身份（第四步 B3）。
//
// 设置中心不走骨架的注册路径（它自己就是中心），但它同样是网络里的一个服务：
//   - 它会主动连接各服务下发设置（push_native.go），这些出站连接的 hello 要带签名，
//     否则 strict 模式下的服务会把它当成冒名者拒掉；
//   - 各服务在 strict 模式下用**名册里 settings-center 的公钥**验它的 hello，
//     所以中心放进名册的自己的名片必须带 pubkey。
//
// 密钥约定与骨架（src/service/auth.go）一致：文件里是 32 字节 Ed25519 种子的
// 无填充 base64url；不存在就生成、存在就读取；内容不是 32 字节种子时启动失败，
// 绝不静默重新生成（重新生成等于悄悄换了一把身份，名册里的公钥会对不上）。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/NouSart/sump/spv2"
)

// helloNonceBytes 是 hello.auth.nonce 的随机字节数（协议规定 16 字节随机数的 base64url）。
const helloNonceBytes = 16

// keyFileName 返回设置中心的签名密钥文件路径：Config.KeyFile 优先，
// 空 = data/keys/settings-center.key；"-" 表示只放内存（loadOrCreateKey 里单独处理）。
func (s *Server) keyFileName() string {
	if s.cfg.KeyFile != "" {
		return s.cfg.KeyFile
	}
	return filepath.Join("data", "keys", selfServiceName+".key")
}

// ensureSigningKey 加载或生成签名密钥（幂等；成功后缓存，运行期只读）。
func (s *Server) ensureSigningKey() error {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	if s.keyReady {
		return nil
	}
	seed, pub, err := s.loadOrCreateKey()
	if err != nil {
		return err
	}
	s.keySeed, s.keyPub, s.keyReady = seed, pub, true
	return nil
}

// loadOrCreateKey 读取或生成私钥种子，并返回对应的 base64url 公钥。
func (s *Server) loadOrCreateKey() ([]byte, string, error) {
	path := s.keyFileName()
	if path == "-" {
		seed := make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return nil, "", fmt.Errorf("生成签名密钥失败: %w", err)
		}
		return seed, signingPublicKeyB64(seed), nil
	}
	raw, err := os.ReadFile(path)
	if err == nil {
		text := strings.TrimSpace(string(raw))
		seed, derr := base64.RawURLEncoding.DecodeString(text)
		if derr != nil {
			return nil, "", fmt.Errorf("签名密钥文件 %s 不是无填充 base64url: %w", path, derr)
		}
		if len(seed) != ed25519.SeedSize {
			return nil, "", fmt.Errorf("签名密钥文件 %s 应为 %d 字节种子，实际 %d 字节", path, ed25519.SeedSize, len(seed))
		}
		return seed, signingPublicKeyB64(seed), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, "", fmt.Errorf("读签名密钥文件 %s 失败: %w", path, err)
	}

	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, "", fmt.Errorf("生成签名密钥失败: %w", err)
	}
	text := base64.RawURLEncoding.EncodeToString(seed)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, "", fmt.Errorf("创建签名密钥目录 %s 失败: %w", dir, err)
	}
	// 权限口径与引导材料、骨架一致：目录 0700、文件 0600。Windows 上 os.Chmod 只能
	// 切换只读位、设置不了 ACL：这里不做有风险的权限改动，只打一行提示，
	// 别让人误以为已经按账户收口了。
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		return nil, "", fmt.Errorf("写签名密钥文件 %s 失败: %w", path, err)
	}
	if runtime.GOOS == "windows" {
		s.logger.Printf("已生成签名密钥 %s（Windows 上 os.Chmod 只能设置只读位、未设置 ACL：请确认该文件仅本机当前用户可读）", path)
	} else {
		s.logger.Printf("已生成签名密钥 %s", path)
	}
	return seed, signingPublicKeyB64(seed), nil
}

// signingPublicKeyB64 返回种子对应的 Ed25519 公钥（32 字节，无填充 base64url）。
func signingPublicKeyB64(seed []byte) string {
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

// PublicKey 返回设置中心自己的验签公钥（32 字节、无填充 base64url）。
//
// 密钥在 Start 时加载；这里也允许按需加载（测试与工具在 Start 之外也能拿公钥）。
// 加载失败返回空串并记日志——空公钥在 strict 名册里必然验不过，不会退化成放行。
func (s *Server) PublicKey() string {
	if err := s.ensureSigningKey(); err != nil {
		s.logger.Printf("加载签名密钥失败: %v", err)
		return ""
	}
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	return s.keyPub
}

// signHello 是设置中心出站连接的 HelloAuthSigner：用中心私钥签 hello.auth。
//
// nonce 每次握手现生成（16 字节随机数的 base64url），ts 取当前 Unix 秒；
// 签名对象由 spv2.HelloSignBytes 唯一给出（name || 0x00 || nonce || 0x00 || ts）。
// 任何失败都返回错误——spv2 会让握手失败，绝不退化成「不带 auth 的 hello」。
func (s *Server) signHello(_ spv2.HelloRequest) (*spv2.HelloAuth, error) {
	if err := s.ensureSigningKey(); err != nil {
		return nil, fmt.Errorf("加载签名密钥失败: %w", err)
	}
	s.keyMu.Lock()
	seed := append([]byte(nil), s.keySeed...)
	s.keyMu.Unlock()

	nonceRaw := make([]byte, helloNonceBytes)
	if _, err := rand.Read(nonceRaw); err != nil {
		return nil, fmt.Errorf("生成 hello nonce 失败: %w", err)
	}
	nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sig := spv2.SignHello(seed, selfServiceName, nonce, ts)
	if sig == "" {
		return nil, fmt.Errorf("hello 签名失败：签名密钥种子不是 %d 字节", ed25519.SeedSize)
	}
	return &spv2.HelloAuth{Name: selfServiceName, TS: ts, Nonce: nonce, Sig: sig}, nil
}
