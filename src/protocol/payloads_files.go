package protocol

// payloads_files.go — files 服务单归属的 Payload 类型。下一步迁回 src/files。

// ---------- 文件链（files 服务） ----------

// FileSavePayload 是 files.save 的 payload：URL 与 base64 二选一；filename 必填
// （占位展示与文本类判断用——文件与图片的结构差异就在名字）。
type FileSavePayload struct {
	URL      string `msgpack:"url,omitempty"`
	Data     string `msgpack:"data,omitempty"` // base64（不含 data: 前缀）
	Filename string `msgpack:"filename"`
	Mime     string `msgpack:"mime,omitempty"` // 可选，缺省时探测
}

// FileSaveResult 是 files.save 的结果。
type FileSaveResult struct {
	ID       string `msgpack:"id"`
	Filename string `msgpack:"filename"`
	Mime     string `msgpack:"mime"`
	Size     int64  `msgpack:"size"`
}

// FileFetchPayload 是 files.fetch 的 payload。
type FileFetchPayload struct {
	ID string `msgpack:"id"`
}

// FileFetchResult 是 files.fetch 的结果（存入时二进制，取时转 base64）。
type FileFetchResult struct {
	ID       string `msgpack:"id"`
	Filename string `msgpack:"filename"`
	Mime     string `msgpack:"mime"`
	Data     string `msgpack:"data"` // base64（不含 data: 前缀）
	Size     int64  `msgpack:"size"`
}

// FileReadPayload 是 files.read 的 payload：读取文件的文本内容（LLM 工具，凭 id 自取）。
// offset / limit 可选；省略时从开头读到 read_max_chars，与旧行为一致。
type FileReadPayload struct {
	ID     string `msgpack:"id"`
	Offset int    `msgpack:"offset,omitempty"` // 起始字符（rune）
	Limit  int    `msgpack:"limit,omitempty"`  // 本次最多返回多少字；0 = read_max_chars
}

// FileReadResult 是 files.read 的结果：文本类文件的内容（超长按 read.max_chars 截断）；
// 二进制文件不支持阅读——以错误形式回绝，不返回本结构。
type FileReadResult struct {
	ID        string `msgpack:"id"`
	Filename  string `msgpack:"filename"`
	Text      string `msgpack:"text"`
	Truncated bool   `msgpack:"truncated"` // true = 内容被截断，未给全（模型可据此决定后续动作）
	// Total 是完整可见文本的字符数（rune）；Next 非 0 表示还有下一块，续读时把它当 offset。
	Total int `msgpack:"total,omitempty"`
	Next  int `msgpack:"next,omitempty"`
	// Warnings 是“读到了但结果不完整/需注意”的事（例如某个工作表读取失败）。
	Warnings []string `msgpack:"warnings,omitempty"`
}

// FileWriteEdit 是一次单元格写入：A1 风格坐标 + 值（v0 统一字符串）。
type FileWriteEdit struct {
	Cell  string `msgpack:"cell"`
	Value string `msgpack:"value"`
}

// FileWritePayload 是 files.write 的 payload：编辑 xlsx 的单元格（就地修改权威副本）。
type FileWritePayload struct {
	ID    string          `msgpack:"id"`
	Sheet string          `msgpack:"sheet"`
	Edits []FileWriteEdit `msgpack:"edits"`
}

// FileWriteResult 是 files.write 的结果：实际写入的单元格数。
type FileWriteResult struct {
	ID      string `msgpack:"id"`
	Sheet   string `msgpack:"sheet"`
	Updated int    `msgpack:"updated"`
}

// WordEditOperation 是 files.edit_word 的一次操作。
// v0 仅支持 op="replace"；后续可通过新增 op 类型扩展复杂编辑能力。
type WordEditOperation struct {
	Op  string `msgpack:"op"`            // 操作类型：replace
	Old string `msgpack:"old,omitempty"` // replace 时被替换的文本
	New string `msgpack:"new,omitempty"` // replace 时的新文本
}

// FileWordEditPayload 是 files.edit_word 的 payload：就地修改 .docx 正文。
type FileWordEditPayload struct {
	ID         string              `msgpack:"id"`
	Operations []WordEditOperation `msgpack:"operations"`
}

// FileWordEditResult 是 files.edit_word 的结果：实际替换的条数。
type FileWordEditResult struct {
	ID       string `msgpack:"id"`
	Replaced int    `msgpack:"replaced"`
}

// ---------- 文档模型链（按节点地址读 / 改；P0 起为 .docx） ----------
//
// 与 edit_word 的差别：edit_word 是"整篇字符串替换"（命中几处改几处），
// 这一组是"先看结构 → 定位节点 → 只改那一处 → 能证明只改了那一处"。

// DocOutlinePayload 是 files.outline 的 payload：先看目录，再决定读哪段。
type DocOutlinePayload struct {
	ID    string `msgpack:"id"`
	Depth int    `msgpack:"depth,omitempty"` // 1（默认）= 只列正文块；2 = 展开表格到单元格段落
}

// DocNode 是结构树上的一个节点（与 docmodel.Node 一一对应的线上形态）。
type DocNode struct {
	ID          string    `msgpack:"id"`
	Type        string    `msgpack:"type"` // paragraph / table / row / cell
	Text        string    `msgpack:"text,omitempty"`
	Level       int       `msgpack:"level,omitempty"`
	Truncated   bool      `msgpack:"truncated,omitempty"`
	ExactAnchor string    `msgpack:"exact_anchor,omitempty"` // 原始文本指纹（range 编辑用）
	Children    []DocNode `msgpack:"children,omitempty"`
}

// DocOutlineResult 是 files.outline 的结果：结构树 + 规模 + 整篇指纹。
// digest 是整篇可见文本的指纹，后续 patch 可把它当 anchor 用（防止照着旧目录改）。
type DocOutlineResult struct {
	ID          string    `msgpack:"id"`
	DocKind     string    `msgpack:"doc_kind"`     // docx（未来 pdf / xlsx / pptx）
	Digest      string    `msgpack:"digest"`       // 规范化空白后的整篇指纹
	ExactDigest string    `msgpack:"exact_digest"` // 未折叠空白的整篇指纹（range 编辑乐观锁）
	Nodes       []DocNode `msgpack:"nodes"`
	NodeCount   int       `msgpack:"node_count"`
	Chars       int       `msgpack:"chars"`
	Tables      int       `msgpack:"tables,omitempty"`
	Parts       int       `msgpack:"parts,omitempty"`
	Warnings    []string  `msgpack:"warnings,omitempty"`
}

// DocReadPayload 是 files.read_range 的 payload：按节点分页读，绕开 read 的字数上限。
type DocReadPayload struct {
	ID     string `msgpack:"id"`
	Node   string `msgpack:"node,omitempty"`   // 空 = 整篇（段落以换行分隔）
	Offset int    `msgpack:"offset,omitempty"` // 起始字符（rune）
	Limit  int    `msgpack:"limit,omitempty"`  // 本次最多返回多少字；0 = 默认 4000
}

// DocReadResult 是 files.read_range 的结果：next 非 0 表示还有下一块，续读带上它当 offset。
type DocReadResult struct {
	ID          string `msgpack:"id"`
	DocKind     string `msgpack:"doc_kind"`
	Digest      string `msgpack:"digest"`
	ExactDigest string `msgpack:"exact_digest"`
	Node        string `msgpack:"node"`
	Text        string `msgpack:"text"`
	Total       int    `msgpack:"total"`
	Next        int    `msgpack:"next,omitempty"`
}

// DocFindPayload 是 files.find 的 payload：只找位置，不改文档。
type DocFindPayload struct {
	ID    string `msgpack:"id"`
	Text  string `msgpack:"text"`
	Node  string `msgpack:"node,omitempty"`  // 限定在某个节点内（空 = 全文）
	Regex bool   `msgpack:"regex,omitempty"` // text 按 Go 正则解释
	Limit int    `msgpack:"limit,omitempty"` // 默认 20，上限 200
}

// DocMatch 是一处命中：节点地址 + 字符区间（rune，左闭右开）+ 上下文。
type DocMatch struct {
	Node        string `msgpack:"node"`
	Run         string `msgpack:"run,omitempty"` // 命中起点所在的 run 地址（docx：body/p12/r3）
	Start       int    `msgpack:"start"`
	End         int    `msgpack:"end"`
	Context     string `msgpack:"context,omitempty"`
	ExactAnchor string `msgpack:"exact_anchor,omitempty"` // 命中节点的原始文本指纹
}

// DocFindResult 是 files.find 的结果：命中列表（同一个节点多处会各占一条）。
type DocFindResult struct {
	ID          string     `msgpack:"id"`
	Digest      string     `msgpack:"digest"`
	ExactDigest string     `msgpack:"exact_digest"`
	Matches     []DocMatch `msgpack:"matches"`
}

// DocRange 是节点文本投影上的字符区间（rune，左闭右开）。

// DocPatchOp 是一次编辑操作。
type DocPatchOp struct {
	Op     string    `msgpack:"op"`               // replace_text / delete_node（P0）
	Node   string    `msgpack:"node"`             // 节点地址（body/p12、body/tbl1/r1/c1/p1）
	Range  *DocRange `msgpack:"range,omitempty"`  // replace_text 的区间；省略 = 整段
	Text   string    `msgpack:"text,omitempty"`   // replace_text 的新文本（\n / \t 按格式语义展开）
	Anchor string    `msgpack:"anchor,omitempty"` // 节点规范化文本指纹（见 docmodel.Fingerprint）
	// ExactAnchor 是节点原始文本指纹（见 docmodel.ExactFingerprint）。带 range 时应优先使用，
	// 因为空白变化也能让旧 rune 坐标失效。
	ExactAnchor string `msgpack:"exact_anchor,omitempty"`
}

// DocPatchPayload 是 files.patch 的 payload：一次调用里多条操作要么全生效，要么全不动。
// anchor 是整篇指纹（outline / read_range 返回的 digest）：非空且不匹配即整批拒绝。
type DocPatchPayload struct {
	ID     string `msgpack:"id"`
	Anchor string `msgpack:"anchor,omitempty"` // 规范化整篇指纹
	// ExactAnchor 是未折叠空白的整篇指纹；与 anchor 同时给出时两者都必须匹配。
	ExactAnchor string       `msgpack:"exact_anchor,omitempty"`
	Operations  []DocPatchOp `msgpack:"operations"`
}

// DocDiff 是一条可回放的变更（改前 / 改后截断成可读长度）。
type DocDiff struct {
	Op     string `msgpack:"op"`
	Node   string `msgpack:"node"`
	Before string `msgpack:"before,omitempty"`
	After  string `msgpack:"after,omitempty"`
}

// DocPatchResult 是 files.patch 的结果：diff 说明改了什么，digest 是改后的整篇指纹。
type DocPatchResult struct {
	ID          string    `msgpack:"id"`
	Applied     int       `msgpack:"applied"`
	Digest      string    `msgpack:"digest"`
	ExactDigest string    `msgpack:"exact_digest"`
	Diff        []DocDiff `msgpack:"diff,omitempty"`
	Warnings    []string  `msgpack:"warnings,omitempty"`
}

// DocVerifyPayload 是 files.verify 的 payload：改完自查。
// digest 是期望的整篇指纹；contains / not_contains 是必须出现 / 必须不出现的片段。
type DocVerifyPayload struct {
	ID          string   `msgpack:"id"`
	Digest      string   `msgpack:"digest,omitempty"`
	Contains    []string `msgpack:"contains,omitempty"`
	NotContains []string `msgpack:"not_contains,omitempty"`
}

// DocVerifyResult 是 files.verify 的结果：ok=false 时 failures 逐条说明哪项没通过。
type DocVerifyResult struct {
	ID       string   `msgpack:"id"`
	OK       bool     `msgpack:"ok"`
	Digest   string   `msgpack:"digest"`
	Failures []string `msgpack:"failures,omitempty"`
}

// PptEditOperation 是 files.edit_ppt 的一次操作。
// v0 仅支持 op="replace"；在所有幻灯片 XML 中替换出现的旧文本。
type PptEditOperation struct {
	Op  string `msgpack:"op"`            // 操作类型：replace
	Old string `msgpack:"old,omitempty"` // replace 时被替换的文本
	New string `msgpack:"new,omitempty"` // replace 时的新文本
}

// FilePptEditPayload 是 files.edit_ppt 的 payload：就地修改 .pptx 幻灯片文本。
type FilePptEditPayload struct {
	ID         string             `msgpack:"id"`
	Operations []PptEditOperation `msgpack:"operations"`
}

// FilePptEditResult 是 files.edit_ppt 的结果：实际替换的条数。
type FilePptEditResult struct {
	ID       string `msgpack:"id"`
	Replaced int    `msgpack:"replaced"`
}

// PdfEditOperation 是 files.edit_pdf 的一次操作。
// v0 支持 set_info / rotate / delete_pages / keep_pages；后续 op（watermark / merge / encrypt / form_fill …）
// 只以 omitempty 追加字段，不改动已有字段语义。
type PdfEditOperation struct {
	Op         string            `msgpack:"op"`                   // 操作类型：set_info / rotate / delete_pages / keep_pages
	Pages      string            `msgpack:"pages,omitempty"`      // 页选集（如 "1-3,5"），空=全部；仅页操作使用
	Degrees    int               `msgpack:"degrees,omitempty"`    // rotate 的顺时针角度：90 / 180 / 270
	Properties map[string]string `msgpack:"properties,omitempty"` // set_info 的元数据键值对（如 title / author）
}

// FilePdfEditPayload 是 files.edit_pdf 的 payload：就地修改 .pdf（元数据或页操作）。
type FilePdfEditPayload struct {
	ID         string             `msgpack:"id"`
	Operations []PdfEditOperation `msgpack:"operations"`
}

// FilePdfEditResult 是 files.edit_pdf 的结果：实际生效的操作数（全成则等于 len(operations)）。
type FilePdfEditResult struct {
	ID      string `msgpack:"id"`
	Applied int    `msgpack:"applied"`
}

// ---------- 设置中心：设置存取 ----------

// SettingView 是一个设置项的当前状态（设置中心对外呈现）。
// Secret 项的 Value 恒为空串（中心根本没有值可回：秘密由服务自己持有）；
// ReadOnly 项的 Value 是服务的启动值，不可改。
