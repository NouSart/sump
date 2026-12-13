// images 服务的核心：把图片动作注册到服务骨架（注册 / 心跳 / 名册 /
// 断线自愈 / 告别见 service 包）。
// save：从 URL 或 base64 保存图片；fetch：把图片转成 base64 发回调用方（llm 取图用）。
package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NouSart/sump/images/store"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/fetchsafe"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// Config 是 images 服务的启动配置。
type Config struct {
	Name              string        // 服务名（注册用，默认 images）
	Listen            string        // 监听地址 host:port
	Center            string        // 设置中心 WS 地址
	HeartbeatInterval time.Duration // 心跳间隔（默认 15s）
	Store             *store.Store  // 图片库
	MaxBytes          int64         // 单图上限（默认 32MiB，对齐 DeepSeek 图片限制；作为声明预设上报）
	DBPath            string        // 元数据库路径（只读项展示用：换它要重启）
	Dir               string        // 图片二进制目录（只读项展示用：换它要重启）
	// FetchAllowLoopback 是仅供测试/显式配置的逃生闸：放行 save{url} 的**首个地址**指向环回
	// （httptest 对端都在 127.0.0.1）。重定向跳永远按严格口径检查，私有/链路本地等照旧拒绝。
	// 生产默认必须为 false——详见 fetchsafe 包头的说明。
	FetchAllowLoopback bool
	// EnrollFile / KeyFile / AuthMode 是连接认证的启动参数，原样交给骨架：
	// 注册令牌文件（空 = 不带令牌；指定了但读不到 → 启动失败）、
	// 签名密钥文件（空 = data/keys/<服务名>.key；"-" = 只放内存）、
	// 入站认证口径 strict / off（空 = 骨架默认 strict；off 仅供本地调试）。
	EnrollFile, KeyFile, AuthMode string
}

// 默认单图上限（32MiB）。
const defaultMaxBytes = 32 << 20

// Server 是 images 服务实例（服务骨架 + 图片库）。
type Server struct {
	*service.Service

	cfg    Config
	logger *log.Logger

	// fetchGuard 是 URL 下载的 SSRF 守卫（协议白名单 + 地址检查 + 重定向逐跳 + 钉 IP），
	// FallbackMaxBytes 保留本服务原有口径（32MiB）。
	fetchGuard fetchsafe.Policy

	setMu    sync.Mutex // 运行时可设项（设置下发 / 拉取即时生效）
	maxBytes int64      // 当前单图上限（字节）
}

// New 创建实例并注册动作。
func New(cfg Config, logger *log.Logger) *Server {
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = defaultMaxBytes
	}
	if cfg.MaxBytes < 1<<20 {
		cfg.MaxBytes = 1 << 20 // 声明以 MB 计——小于 1MiB 的引导值归一到 1MiB
	}
	s := &Server{cfg: cfg, logger: logger, maxBytes: cfg.MaxBytes}
	// 下载守卫：兜底上限沿用本服务原口径（32MiB）；逃生闸只由 Config 显式打开。
	s.fetchGuard = fetchsafe.Policy{AllowLoopback: cfg.FetchAllowLoopback, FallbackMaxBytes: defaultMaxBytes}
	s.Service = service.New(service.Config{
		Name:              cfg.Name,
		Title:             "图片",
		Listen:            cfg.Listen,
		Center:            cfg.Center,
		HeartbeatInterval: cfg.HeartbeatInterval,
		EnrollFile:        cfg.EnrollFile,
		KeyFile:           cfg.KeyFile,
		AuthMode:          cfg.AuthMode,
		ActionTimeout:     60 * time.Second, // save 含下载，放宽动作超时
		// 入站 body 装的是 base64 图片（约为原始字节的 4/3），上限须随单图上限放宽；
		// 否则一张合法大小的图会在协议层被 1MiB 默认读限直接断开。
		MaxMessageBytes: cfg.MaxBytes/3*4 + 1<<20,
		Description:     "图片服务：保存图片（URL/base64），按需转 base64 发回调用方",
		// 名片不在这里声明：名册条目里的 methods 就是下面注册的这份声明。
		Logger: logger,
	})
	// 可设置项：预设 = 本服务的启动引导值（来源由服务自己决定）。
	s.HandleSetting("max_mb", strconv.FormatInt(cfg.MaxBytes>>20, 10), func(v string) error {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			return fmt.Errorf("需要 ≥1 的整数（MB），收到 %q", v)
		}
		s.setMu.Lock()
		s.maxBytes = n << 20
		s.setMu.Unlock()
		return nil
	}, service.Label("单张图片大小上限"),
		service.Hint("超过这个大小的图片会被拒绝"),
		service.As("number"),
		service.Unit("MB"))
	// 名片：method 声明是唯一来源——名册条目里的 methods 就是下面这份（Tool / LongRunning /
	// Batchable 直接读同名标志；给模型看的说明取 Schema 顶层 description）。
	// 三个动作都同步回包（LongRunning=false）；批量调用没有契约也没有测试（Batchable=false）。
	s.HandleNative(spv2.Method{
		Name: "save", Tool: true, LongRunning: false, Batchable: false,
		Description: "保存图片（URL 或 base64）→ {id, mime, size}",
		Input: describedObjectSchema("{url} 或 {data(base64), mime}", map[string]any{
			"url":  stringSchema("图片下载地址（与 data 二选一）"),
			"data": stringSchema("图片内容的 base64，不含 data: 前缀（与 url 二选一）"),
			"mime": stringSchema("MIME 类型，缺省时按内容探测"),
		}),
		Output: describedObjectSchema("{id, mime, size}", map[string]any{
			"id":   stringSchema("图片 id（凭它 fetch / fetch_full）"),
			"mime": stringSchema("最终 MIME 类型"),
			"size": integerSchema("原图字节数"),
		}, "id", "mime", "size"),
	}, s.nativeSave)
	s.HandleNative(spv2.Method{
		Name: "fetch", Tool: true, LongRunning: false, Batchable: false,
		Description: "取缩略图/矩形窗口（base64 返回），永远不给原图",
		Input: describedObjectSchema("{id, x1?,y1?,x2?,y2?, max_side?}（不带坐标 = 缩略图，长边 ≤ max_side 默认 768；给矩形 = 该区域的原图，坐标是原图像素）", map[string]any{
			"id":       stringSchema("图片 id"),
			"x1":       integerSchema("窗口左上角 x（原图像素）"),
			"y1":       integerSchema("窗口左上角 y（原图像素）"),
			"x2":       integerSchema("窗口右下角 x（原图像素，左闭右开）"),
			"y2":       integerSchema("窗口右下角 y（原图像素，左闭右开）"),
			"max_side": integerSchema("返回图长边上限（像素），0 = 默认 768"),
		}, "id"),
		Output: imageFetchResultSchema("{id, mime, data(base64), size, original_width, original_height, width, height, x1,y1,x2,y2, downscaled, data_bytes}（原图尺寸与本次窗口都回传，方便平移）"),
	}, s.nativeFetch)
	s.HandleNative(spv2.Method{
		Name: "fetch_full", Tool: false, LongRunning: false, Batchable: false,
		Description: "原图（不做任何处理），服务间调用专用，不给模型",
		Input: describedObjectSchema("{id}", map[string]any{
			"id": stringSchema("图片 id"),
		}, "id"),
		Output: imageFetchResultSchema("{id, mime, data(base64), size}（原图，不做任何处理；服务间调用专用，不给模型）"),
	}, s.nativeFetchFull)
	// 只读项：启动参数带起来的（换它要重启服务）。db/dir 是存储身份——运行中换库/换目录
	// 意味着一批在途读写换个落点，不做（宁可不给旋钮，也不给一个会撕开的旋钮）。
	s.HandleReadOnly("db", cfg.DBPath)
	s.HandleReadOnly("dir", cfg.Dir)
	s.HandleReadOnly("name", cfg.Name)
	s.HandleReadOnly("addr", cfg.Listen)
	s.HandleReadOnly("center", cfg.Center)
	return s
}

// maxBytesNow 返回当前单图上限（字节）。
func (s *Server) maxBytesNow() int64 {
	s.setMu.Lock()
	defer s.setMu.Unlock()
	return s.maxBytes
}

// ---------- 动作 ----------

// nativeSave 保存一张图片：URL 或 base64 二选一。
func (s *Server) nativeSave(_ context.Context, call *spv2.Call) error {
	out, err := s.save(call.Frame.Body)
	if err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	return call.Reply(out)
}

func (s *Server) save(body []byte) (any, error) {
	var p protocol.ImageSavePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	var data []byte
	var mimeHint string
	var err error
	limit := s.maxBytesNow()
	switch {
	case strings.TrimSpace(p.URL) != "":
		// 模型给的 URL 一律走 fetchsafe 守卫下载（限时、限大小、SSRF 四连检），本服务不再自带下载体。
		data, mimeHint, err = s.fetchGuard.Fetch(p.URL, limit)
	case strings.TrimSpace(p.Data) != "":
		data, err = base64.StdEncoding.DecodeString(p.Data)
	default:
		return nil, errors.New("save: url 或 data 必填")
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("save: 图片为空")
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("save: 图片超过 %d 字节上限", limit)
	}
	mime := p.Mime
	if mime == "" {
		mime = mimeHint
	}
	if mime == "" {
		mime = http.DetectContentType(data)
	}
	id, err := s.cfg.Store.Save(data, mime)
	if err != nil {
		return nil, fmt.Errorf("保存失败: %w", err)
	}
	s.logger.Printf("已保存图片 %s（%s, %d 字节）", id, mime, len(data))
	return protocol.ImageSaveResult{ID: id, Mime: mime, Size: int64(len(data))}, nil
}

// nativeFetch 取一张图，把图片转成 base64 发回调用方。**永远不给原图**——这是模型走的那条路。
//
// 两种取法（见 protocol.ImageFetchPayload）：
//   - 给矩形（x1,y1,x2,y2）：该区域的原图，超上限等比缩小
//   - 什么参数都不给：整图缩略图（长边 ≤ max_side，默认 768）
//
// 为什么要缩略图/窗口：整张 8MB 截图 base64 之后 ~11MB，一次就把模型上下文撑爆。
// 缩略图先让模型看清「大概是什么」，要看细节再用矩形平移窗口取局部原图。
// 要原图的是服务（reasoner 内联用户刚发的图），走 fetch_full——那个动作不进工具列表。
func (s *Server) nativeFetch(_ context.Context, call *spv2.Call) error {
	out, err := s.fetch(call.Frame.Body)
	if err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	return call.Reply(out)
}

func (s *Server) fetch(body []byte) (any, error) {
	var p protocol.ImageFetchPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if p.ID == "" {
		return nil, errors.New("fetch: id 必填")
	}
	data, mime, err := s.cfg.Store.Load(p.ID)
	if err != nil {
		return nil, err
	}

	img, format, err := decodeImage(data)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w（要原图请用 fetch_full）", err)
	}
	b := img.Bounds()
	maxSide := p.MaxSide
	if maxSide <= 0 {
		maxSide = defaultMaxSide
	}
	if maxSide < minMaxSide {
		maxSide = minMaxSide
	}
	if maxSide > maxMaxSide {
		maxSide = maxMaxSide
	}

	rect, cropped, err := cropRect(img, p.X1, p.Y1, p.X2, p.Y2)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	out := img
	if cropped && rect != b {
		out = cropImage(img, rect)
	}
	before := out.Bounds()
	out, scaled := scaleToFit(out, maxSide)
	// encMime 跟着编码器的实际产物走：format=="jpeg" 出 JPEG，其余（PNG/GIF 源）出 PNG——
	// 过去这里硬编码 image/jpeg，PNG 字节被贴上 JPEG 标签，属于指鹿为马。
	enc, encMime, w, h, shrunk, err := encodeFit(out, format == "jpeg")
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	if !scaled && !cropped && len(enc) >= len(data) {
		// 原图本来就小（索引色 PNG 之类）：重编码成 JPEG 只会更大，原样发回。
		return protocol.ImageFetchResult{
			ID: p.ID, Mime: mime, Data: base64.StdEncoding.EncodeToString(data), Size: int64(len(data)),
			OriginalWidth: b.Dx(), OriginalHeight: b.Dy(), Width: b.Dx(), Height: b.Dy(),
			X1: rect.Min.X, Y1: rect.Min.Y, X2: rect.Max.X, Y2: rect.Max.Y, DataBytes: len(data),
		}, nil
	}
	return protocol.ImageFetchResult{
		ID: p.ID, Mime: encMime, Data: base64.StdEncoding.EncodeToString(enc), Size: int64(len(data)),
		OriginalWidth: b.Dx(), OriginalHeight: b.Dy(),
		Width: w, Height: h,
		X1: rect.Min.X, Y1: rect.Min.Y, X2: rect.Max.X, Y2: rect.Max.Y,
		Downscaled: scaled || shrunk || before.Dx() != w || before.Dy() != h,
		DataBytes:  len(enc),
	}, nil
}

// nativeFetchFull 原样发回整张图（服务间调用：reasoner 内联用户刚发的图）。
// 不进工具列表（method 的 Tool=false）：模型拿不到这条逃逸通道，才不会一把撑爆上下文。
func (s *Server) nativeFetchFull(_ context.Context, call *spv2.Call) error {
	out, err := s.fetchFull(call.Frame.Body)
	if err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	return call.Reply(out)
}

func (s *Server) fetchFull(body []byte) (any, error) {
	var p protocol.ImageFetchPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if p.ID == "" {
		return nil, errors.New("fetch_full: id 必填")
	}
	data, mime, err := s.cfg.Store.Load(p.ID)
	if err != nil {
		return nil, err
	}
	return protocol.ImageFetchResult{
		ID: p.ID, Mime: mime, Data: base64.StdEncoding.EncodeToString(data), Size: int64(len(data)),
		DataBytes: len(data),
	}, nil
}

// ---------- JSON Schema 小工具 ----------

func stringSchema(desc string) map[string]any {
	m := map[string]any{"type": "string"}
	if desc != "" {
		m["description"] = desc
	}
	return m
}

func integerSchema(desc string) map[string]any {
	m := map[string]any{"type": "integer"}
	if desc != "" {
		m["description"] = desc
	}
	return m
}

func booleanSchema(desc string) map[string]any {
	m := map[string]any{"type": "boolean"}
	if desc != "" {
		m["description"] = desc
	}
	return m
}

func objectSchema(properties map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		req := make([]any, len(required))
		for i, name := range required {
			req[i] = name
		}
		m["required"] = req
	}
	return m
}

// describedObjectSchema 是带顶层 description 的对象 Schema。
// 给模型看的「这个动作接受什么/回什么」取自这里（Schema 顶层 description，读法见
// protocol.SchemaDescription），所以只写一次：写进 Schema，不再另写名片。
func describedObjectSchema(desc string, properties map[string]any, required ...string) map[string]any {
	m := objectSchema(properties, required...)
	if desc != "" {
		m["description"] = desc
	}
	return m
}

// imageFetchResultSchema 是 fetch / fetch_full 共用的结果形态（protocol.ImageFetchResult 的全部字段）。
// fetch_full 只填 id / mime / data / size / data_bytes，窗口与缩放字段留零值。
func imageFetchResultSchema(desc string) map[string]any {
	return describedObjectSchema(desc, map[string]any{
		"id":              stringSchema("图片 id"),
		"mime":            stringSchema("本次返回内容的 MIME 类型"),
		"data":            stringSchema("图片内容的 base64，不含 data: 前缀"),
		"size":            integerSchema("原图字节数（存储里的那份）"),
		"original_width":  integerSchema("原图宽（像素）"),
		"original_height": integerSchema("原图高（像素）"),
		"width":           integerSchema("本次返回图宽（像素）"),
		"height":          integerSchema("本次返回图高（像素）"),
		"x1":              integerSchema("本次返回窗口左上角 x（原图像素）"),
		"y1":              integerSchema("本次返回窗口左上角 y（原图像素）"),
		"x2":              integerSchema("本次返回窗口右下角 x（原图像素）"),
		"y2":              integerSchema("本次返回窗口右下角 y（原图像素）"),
		"downscaled":      booleanSchema("true = 返回图被缩小过"),
		"data_bytes":      integerSchema("本次返回内容的字节数（base64 之前）"),
	}, "id", "mime", "data", "size")
}
