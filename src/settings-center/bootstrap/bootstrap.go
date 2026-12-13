// Package bootstrap 生成设置中心的「引导材料」：注册令牌清单、各服务的注册令牌、主人令牌。
//
// 文件布局（都在 <data>/bootstrap/ 下）：
//   - enrollment.json：服务名 → {注册令牌的 SHA-256（十六进制）, 是否门户}。**不存明文令牌**。
//   - <服务名>.token：该服务的注册令牌明文（服务启动时用 -enroll 指定）。
//   - owner.token：主人令牌明文（门户登录用；A 步只负责生成）。
//
// 幂等：已存在的令牌文件与清单条目一律复用，不覆盖；只有缺失的那一边才补。
// 门户标记是**准入**而不是自称：只有清单里登记为门户的名字，才允许在注册名片上声明
// portal 能力标签（见 settings-center server 的 checkPortalTag）。没有显式传 -portal 时
// 沿用清单里已有的标记（新建条目为非门户）；显式传了就以最新一次为准。
// 令牌是 32 字节随机数的无填充 base64url（43 个字符）。
//
// 权限：目录 0700、文件 0600。Windows 上 os.Chmod 只能切换只读位，设置不了 ACL；
// 这里不为了"看起来安全"去改 ACL（那需要平台相关 API，且改错了会锁死数据目录），
// 调用方把这一点如实告诉用户（见 Result.PermissionNote）。
package bootstrap

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const (
	// DirName 是引导材料在数据目录下的子目录名。
	DirName = "bootstrap"
	// ManifestFile 是「服务名 → 注册令牌哈希」的文件名。
	ManifestFile = "enrollment.json"
	// OwnerTokenFile 是主人令牌的文件名。
	OwnerTokenFile = "owner.token"

	// tokenBytes 是令牌的随机字节数（256 位）。
	tokenBytes = 32
)

// Entry 是清单里一个服务名的登记项。
type Entry struct {
	// Hash 是注册令牌的 SHA-256（十六进制小写）。明文令牌只在 <服务名>.token 里。
	Hash string `json:"hash"`
	// Portal 表示该名字被登记为门户：它的注册名片可以声明 portal 能力标签，
	// 从而可以替自己的主体签发能力令牌（见 protocol.CapPortal）。
	Portal bool `json:"portal"`
}

// Manifest 是「服务名 → 登记项（令牌哈希 + 门户标记）」。
// 明文令牌只在各自的 <服务名>.token 里，清单里永远不出现。
type Manifest map[string]Entry

// Dir 返回引导材料目录。
func Dir(dataDir string) string { return filepath.Join(dataDir, DirName) }

// ManifestPath 返回清单文件路径。
func ManifestPath(dataDir string) string { return filepath.Join(Dir(dataDir), ManifestFile) }

// OwnerTokenPath 返回主人令牌文件路径。
func OwnerTokenPath(dataDir string) string { return filepath.Join(Dir(dataDir), OwnerTokenFile) }

// TokenPath 返回某个服务的注册令牌文件路径。
func TokenPath(dataDir, service string) string {
	return filepath.Join(Dir(dataDir), service+".token")
}

// HashToken 返回注册令牌的 SHA-256（十六进制小写）。设置中心校验注册时用同一口径。
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// LoadManifest 读取清单。文件不存在返回 os.ErrNotExist（调用方据此区分"首次引导"与"数据坏了"）。
// 内容做形状校验：名字非空、哈希是 64 位十六进制；不合法直接报错，不猜。
//
// 兼容旧格式：条目是字符串时按「只有哈希、非门户」读入（旧引导没有门户概念，
// 不要凭空把它当成门户——那等于把能力授予放宽）。保留的旧条目会在下一次 Save 时迁成新形状。
func LoadManifest(path string) (Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("解析注册令牌清单 %s 失败: %w", path, err)
	}
	m := make(Manifest, len(parsed))
	for name, item := range parsed {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("注册令牌清单 %s 里有空服务名", path)
		}
		entry, err := decodeEntry(item)
		if err != nil {
			return nil, fmt.Errorf("注册令牌清单 %s 里 %q 的登记项非法: %w", path, name, err)
		}
		if !validHash(entry.Hash) {
			return nil, fmt.Errorf("注册令牌清单 %s 里 %q 的哈希不是 64 位十六进制", path, name)
		}
		m[name] = entry
	}
	return m, nil
}

// decodeEntry 解析一个登记项：新版是 {hash, portal} 对象，旧版是裸的哈希字符串。
func decodeEntry(raw json.RawMessage) (Entry, error) {
	var hash string
	if err := json.Unmarshal(raw, &hash); err == nil {
		return Entry{Hash: hash}, nil
	}
	var entry Entry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return Entry{}, err
	}
	return entry, nil
}

// Save 原子写清单（同目录临时文件 + rename），权限 0600。
func (m Manifest) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("创建引导目录失败: %w", err)
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("编码注册令牌清单失败: %w", err)
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ManifestFile+".tmp-*")
	if err != nil {
		return fmt.Errorf("创建清单临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // 成功 rename 后这里删不到东西
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写清单临时文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭清单临时文件失败: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("设置清单文件权限失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("替换注册令牌清单失败: %w", err)
	}
	return nil
}

// Options 是一次引导的输入。
type Options struct {
	DataDir  string   // 数据目录（引导材料落在 <DataDir>/bootstrap/）
	Services []string // 需要注册令牌的服务名（逗号分隔由调用方解析；这里接受切片）
	// Portals 是门户服务名（可以替自己的主体签发能力令牌的名字）。
	// PortalSet 为 true 时以它为准：清单里在其中的名字标为门户，其余名字标为非门户
	// （重复执行是幂等的，后一次覆盖前一次）；为 false 时保留清单里已有的标记，
	// 只有本次新建的条目落「非门户」。
	Portals   []string
	PortalSet bool
}

// Result 是一次引导的结果：路径与"哪些新建、哪些复用"。幂等执行第二次时 Created 为空。
type Result struct {
	ManifestPath   string
	OwnerTokenPath string
	TokenPaths     map[string]string // 服务名 → 令牌文件路径
	Created        []string          // 本次新生成令牌的服务
	Reused         []string          // 清单哈希与令牌文件都在、且一致
	Recovered      []string          // 只有令牌文件在：按文件补登哈希
	Regenerated    []string          // 只有哈希在：令牌明文已丢，只能重发（会更新该条哈希）
	OwnerCreated   bool              // 本次新生成主人令牌
	PermissionNote string            // 平台权限限制的如实说明（Windows：未设置 ACL）
	Portals        []string          // 本次之后的门户服务名（按名字排序）
	PortalsWritten bool              // 本次是否按 -portal 重写了门户标记
	UnknownPortals []string          // -portal 里不在清单中的名字（没有生效，控制台提示）
}

// Ensure 幂等地生成引导材料：已存在的一律复用，不覆盖。
// 两种"只有一半"的状态按可用的一边补齐：
//   - 令牌文件在、清单没登记 → 以文件为准补哈希（Recovered）；
//   - 清单有哈希、令牌文件丢了 → 明文不可恢复，重新发一个令牌并更新该条哈希（Regenerated）。
//
// 若清单哈希与令牌文件对不上（有人手改过），直接报错：两边都"看起来对"时不能猜哪边算数。
func Ensure(opts Options) (Result, error) {
	dataDir := opts.DataDir
	if dataDir == "" {
		dataDir = "data"
	}
	res := Result{
		ManifestPath:   ManifestPath(dataDir),
		OwnerTokenPath: OwnerTokenPath(dataDir),
		TokenPaths:     map[string]string{},
	}
	if err := os.MkdirAll(Dir(dataDir), 0o700); err != nil {
		return res, fmt.Errorf("创建引导目录 %s 失败: %w", Dir(dataDir), err)
	}

	manifest, err := LoadManifest(res.ManifestPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		manifest = Manifest{}
	case err != nil:
		return res, err
	}

	for _, name := range normalizeNames(opts.Services) {
		tokenPath := TokenPath(dataDir, name)
		res.TokenPaths[name] = tokenPath
		token, tokenExists, err := readTokenFile(tokenPath)
		if err != nil {
			return res, err
		}
		entry, ok := manifest[name]
		hasHash := ok && entry.Hash != ""

		switch {
		case hasHash && tokenExists:
			if got := HashToken(token); got != entry.Hash {
				return res, fmt.Errorf("服务 %q 的注册令牌文件 %s 与清单里的哈希不符（清单 %s）：两边都像对的，先决定以哪边为准再启动",
					name, tokenPath, res.ManifestPath)
			}
			res.Reused = append(res.Reused, name)
		case hasHash && !tokenExists:
			fresh, err := newToken()
			if err != nil {
				return res, err
			}
			if err := writeTokenFile(tokenPath, fresh); err != nil {
				return res, err
			}
			// 密钥重发只换哈希：门户标记是准入决定，不随令牌明文丢失而改动。
			entry.Hash = HashToken(fresh)
			manifest[name] = entry
			res.Regenerated = append(res.Regenerated, name)
		case !hasHash && tokenExists:
			entry.Hash = HashToken(token)
			manifest[name] = entry
			res.Recovered = append(res.Recovered, name)
		default:
			fresh, err := newToken()
			if err != nil {
				return res, err
			}
			if err := writeTokenFile(tokenPath, fresh); err != nil {
				return res, err
			}
			manifest[name] = Entry{Hash: HashToken(fresh)}
			res.Created = append(res.Created, name)
		}
	}

	if _, exists, err := readTokenFile(res.OwnerTokenPath); err != nil {
		return res, err
	} else if !exists {
		fresh, err := newToken()
		if err != nil {
			return res, err
		}
		if err := writeTokenFile(res.OwnerTokenPath, fresh); err != nil {
			return res, err
		}
		res.OwnerCreated = true
	}

	// 门户标记：显式传了 -portal 就以它为准（清单里未列出的名字标为非门户）；
	// 没传就沿用清单里已有的标记，新建条目保持「非门户」。
	portalSet := map[string]bool{}
	for _, name := range normalizeNames(opts.Portals) {
		portalSet[name] = true
	}
	if opts.PortalSet {
		for name, entry := range manifest {
			entry.Portal = portalSet[name]
			manifest[name] = entry
		}
		res.PortalsWritten = true
	}
	for _, name := range sortedNames(manifest) {
		if manifest[name].Portal {
			res.Portals = append(res.Portals, name)
		}
	}
	for _, name := range normalizeNames(opts.Portals) {
		if _, ok := manifest[name]; !ok {
			res.UnknownPortals = append(res.UnknownPortals, name)
		}
	}

	if err := manifest.Save(res.ManifestPath); err != nil {
		return res, err
	}
	// 已登记但不在本次 -services 里的服务也给出去处：控制台要能列出全部令牌文件。
	for name := range manifest {
		if _, ok := res.TokenPaths[name]; !ok {
			res.TokenPaths[name] = TokenPath(dataDir, name)
		}
	}
	if runtime.GOOS == "windows" {
		res.PermissionNote = "Windows 上只设置了文件只读位（os.Chmod），未设置 ACL：请确认 data/bootstrap 仅本机当前用户可读"
	}
	return res, nil
}

// normalizeNames 去空白、去重、保持首次出现顺序：同样的 -services 永远生成同样的清单。
func normalizeNames(names []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// sortedNames 返回清单里的服务名（排序后，控制台与结果的可重复输出用）。
func sortedNames(m Manifest) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// readTokenFile 读取令牌明文：去首尾空白；空文件按损坏报错（不拿空令牌注册）。
// 文件不存在返回 (\"\", false, nil)，由调用方决定补发还是补登。
func readTokenFile(path string) (string, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("读取令牌文件 %s 失败: %w", path, err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", true, fmt.Errorf("令牌文件 %s 为空", path)
	}
	return token, true, nil
}

// writeTokenFile 写明文令牌（附一个换行，便于命令行读取），权限 0600。
func writeTokenFile(path, token string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("创建引导目录失败: %w", err)
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		return fmt.Errorf("写令牌文件 %s 失败: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("设置令牌文件 %s 的权限失败: %w", path, err)
	}
	return nil
}

// newToken 生成 32 字节随机令牌（无填充 base64url）。
func newToken() (string, error) {
	buf := make([]byte, tokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成随机令牌失败: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// validHash 判断字符串是不是 SHA-256 的十六进制（小写，64 字符）。
func validHash(hash string) bool {
	if len(hash) != sha256.Size*2 {
		return false
	}
	for _, c := range hash {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
