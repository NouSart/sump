package protocol

import "testing"

// Category A′：能力令牌（第四步 D 的协议加法）。
//
// 帧头 cap 的载荷与签发 / 验签助手属于协议契约：任何语言的实现都必须能
// 签发与校验同一种令牌，所以这些名字留在协议包，并按 exports_*_test.go 的规矩
// 显式登记（多一个少一个都编译 / 失败）。
var exportsCapability = map[string]bool{
	// capability.go — 载荷与角色
	"CapabilityClaims": true,
	"RoleOwner":        true,
	"RoleGuest":        true,

	// capability.go — 能力名（caps 数组的取值）
	"CapShell":        true,
	"CapFilesWrite":   true,
	"CapAdmin":        true,
	"CapApprove":      true,
	"CapSessionRead":  true,
	"CapSessionWrite": true,
	// 名册卡片上的能力标签（不是令牌 caps 的取值）
	"CapPortal": true,

	// capability.go — guest 的封顶表
	"GuestForbiddenCaps": true,

	// capability.go — 助手
	"SignCapability":  true,
	"ParseCapability": true,

	// capability.go — 账本裁定的回执（第四步 D 收口）
	"CapVerifyResult": true,
}

func TestExportsCapability(t *testing.T) {
	checkCategory(t, "capability", exportsCapability)
}

func init() {
	registerCategory("capability", exportsCapability)
}
