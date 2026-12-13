package tests

// 写入类入口的能力检查（第四步 D3-1b，files 侧）：save / write / edit_word / edit_ppt /
// edit_pdf / patch 会改变库里的文件，必须持 `files.write` 能力；只读方法不要求能力。
//
// 三条边界各自验一次，且拒绝必须**零副作用**（库目录逐文件比对内容哈希：一个文件都不许多、
// 已存文件的字节不许变）：
//   - 调用方自己签发的 files.write 令牌 → 放行（写入类真的落库）；
//   - 不带令牌 / guest 令牌（caps 为空）/ 无关签发者 → permission_denied，且目录快照不变；
//   - 只读方法（fetch / read / outline / read_range / find / verify）不带令牌照样能用。
//
// 拒绝用的载荷都是「带令牌时真的会成功」的合法载荷（真实 xlsx / docx / pptx / pdf），
// 不是靠格式错误混过入口——否则测的是参数校验，不是能力检查。

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NouSart/sump/files/payloads"
	"github.com/NouSart/sump/protocol"
)

// snapshotDir 抓目录快照：相对路径 → "dir" 或 "字节数:sha256"。
// 只读快照本身不改盘，可以前后各抓一次逐项比对。
func snapshotDir(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		if d.IsDir() {
			out[rel] = "dir"
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		sum := sha256.Sum256(data)
		out[rel] = fmt.Sprintf("%d:%s", len(data), hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatalf("抓目录快照失败: %v", err)
	}
	return out
}

// assertSameSnapshot 断言拒绝路径没有改动库目录：文件集合、字节数与内容哈希逐项相同。
func assertSameSnapshot(t *testing.T, before, after map[string]string) {
	t.Helper()
	for path, want := range before {
		got, ok := after[path]
		if !ok {
			t.Fatalf("拒绝路径删掉了文件 %s", path)
		}
		if got != want {
			t.Fatalf("拒绝路径改动了文件 %s: %s → %s", path, want, got)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			t.Fatalf("拒绝路径留下了新文件 %s", path)
		}
	}
}

// saveForFixture 用放行身份存一份夹具文件并返回 id（能力用例自己造真实载荷用）。
func saveForFixture(t *testing.T, addr, filename string, data []byte) string {
	t.Helper()
	rp := call(t, addr, "save", protocol.FileSavePayload{
		Data:     base64.StdEncoding.EncodeToString(data),
		Filename: filename,
	})
	if !rp.OK {
		t.Fatalf("造夹具 save(%s) 失败: %s", filename, rp.Error)
	}
	var sr protocol.FileSaveResult
	if err := protocol.DecodeRaw(rp.Data, &sr); err != nil {
		t.Fatal(err)
	}
	return sr.ID
}

// TestWriteMethodsAcceptFilesWriteToken 验证放行路径：带自己签发的 files.write 令牌时，
// save / write 都真的落库（不是只在入口放行）。
func TestWriteMethodsAcceptFilesWriteToken(t *testing.T) {
	sc := startStubCenter(t)
	srv := startFiles(t, sc.URL(), 4000)

	saved := saveForFixture(t, srv.WsURL(), "cap-ok.txt", []byte("带令牌写入"))
	// save 已经落库：read 不带令牌也能读到它（只读方法不要求能力）。
	rp, err := callServiceWithToken(srv.WsURL(), "trace-file", "test", "", "read",
		protocol.FileReadPayload{ID: saved})
	if err != nil {
		t.Fatal(err)
	}
	if !rp.OK {
		t.Fatalf("只读 read 不带令牌应放行: %s", rp.Error)
	}
	var rr protocol.FileReadResult
	if err := protocol.DecodeRaw(rp.Data, &rr); err != nil {
		t.Fatal(err)
	}
	if rr.Text != "带令牌写入" {
		t.Fatalf("read 内容不符: %+v", rr)
	}

	// write 在带令牌时真的改格。
	xlsxID := saveForFixture(t, srv.WsURL(), "cap-ok.xlsx", makeXlsx(t))
	rp, err = callServiceWithToken(srv.WsURL(), "trace-file", "test", filesWriteToken("test"), "write",
		payloads.FileWritePayload{ID: xlsxID, Sheet: "Sheet1",
			Edits: []payloads.FileWriteEdit{{Cell: "A1", Value: "带令牌改格"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !rp.OK {
		t.Fatalf("带 files.write 令牌的 write 应放行: %s", rp.Error)
	}
	var wr payloads.FileWriteResult
	if err := protocol.DecodeRaw(rp.Data, &wr); err != nil {
		t.Fatal(err)
	}
	if wr.Updated != 1 {
		t.Fatalf("write 应真的改 1 格: %+v", wr)
	}
}

// TestWriteMethodsWithoutFilesWriteTokenDenied 验证拒绝路径：不带令牌 / guest / 无关签发者
// 对每个写入类方法都回 permission_denied，且库目录快照逐项不变。
func TestWriteMethodsWithoutFilesWriteTokenDenied(t *testing.T) {
	sc := startStubCenter(t)
	srv, root := startFilesIn(t, sc.URL(), 4000)

	// 先用放行身份造真实夹具：xlsx / docx / pptx / pdf 各一份。
	xlsxID := saveForFixture(t, srv.WsURL(), "cap.xlsx", makeXlsx(t))
	docxID := saveForFixture(t, srv.WsURL(), "cap.docx", makeDocx(t, "旧文本"))
	pptxID := saveForFixture(t, srv.WsURL(), "cap.pptx", makePptx(t, []string{"幻灯片 A"}))
	pdfID := saveForFixture(t, srv.WsURL(), "cap.pdf", makePdf(t, "第一页"))
	before := snapshotDir(t, root)

	// 这五条载荷在带令牌时都会成功（见 TestWriteMethodsAcceptFilesWriteToken 的同类断言）。
	writes := []struct {
		name   string
		action string
		input  any
	}{
		{"save", "save", protocol.FileSavePayload{
			Data: base64.StdEncoding.EncodeToString([]byte("被拒的写入")), Filename: "cap-denied.txt"}},
		{"write", "write", payloads.FileWritePayload{ID: xlsxID, Sheet: "Sheet1",
			Edits: []payloads.FileWriteEdit{{Cell: "A1", Value: "被拒的改格"}}}},
		{"edit_word", "edit_word", payloads.FileWordEditPayload{ID: docxID,
			Operations: []payloads.WordEditOperation{{Op: "replace", Old: "旧文本", New: "被拒的新文本"}}}},
		{"edit_ppt", "edit_ppt", payloads.FilePptEditPayload{ID: pptxID,
			Operations: []payloads.PptEditOperation{{Op: "replace", Old: "幻灯片 A", New: "被拒的新标题"}}}},
		{"edit_pdf", "edit_pdf", payloads.FilePdfEditPayload{ID: pdfID,
			Operations: []payloads.PdfEditOperation{{Op: "rotate", Degrees: 90}}}},
		{"patch", "patch", payloads.DocPatchPayload{ID: docxID,
			Operations: []payloads.DocPatchOp{{Op: "replace_text", Node: "body/p1", Text: "被拒的补丁"}}}},
	}
	tokens := []struct {
		name  string
		token string
	}{
		{"不带令牌", ""},
		{"guest 令牌", testCapabilityToken("test", protocol.RoleGuest, nil)},
		{"无关签发者", testCapabilityToken("reasoner", protocol.RoleOwner, []string{protocol.CapFilesWrite})},
	}
	for _, tk := range tokens {
		for _, w := range writes {
			t.Run(tk.name+"/"+w.name, func(t *testing.T) {
				rp, err := callServiceWithToken(srv.WsURL(), "trace-cap", "test", tk.token, w.action, w.input)
				if err != nil {
					t.Fatal(err)
				}
				if rp.OK {
					t.Fatalf("%s 没有 files.write 能力却成功了", w.action)
				}
				if !strings.Contains(rp.Error, protocol.CapFilesWrite) {
					t.Fatalf("拒绝信息应点名缺少的能力 %q: %s", protocol.CapFilesWrite, rp.Error)
				}
			})
		}
	}
	assertSameSnapshot(t, before, snapshotDir(t, root))
}

// TestReadMethodsNeedNoFilesWriteToken 验证只读方法不要求能力：不带令牌也能取回 / 读 / 自查。
func TestReadMethodsNeedNoFilesWriteToken(t *testing.T) {
	sc := startStubCenter(t)
	srv := startFiles(t, sc.URL(), 4000)
	docxID := saveForFixture(t, srv.WsURL(), "cap-ro.docx", makeDocx(t, "只读文本"))
	xlsxID := saveForFixture(t, srv.WsURL(), "cap-ro.xlsx", makeXlsx(t))

	reads := []struct {
		action string
		input  any
	}{
		{"fetch", payloads.FileFetchPayload{ID: docxID}},
		{"read", protocol.FileReadPayload{ID: xlsxID}},
		{"outline", payloads.DocOutlinePayload{ID: docxID}},
		{"read_range", payloads.DocReadPayload{ID: docxID}},
		{"find", payloads.DocFindPayload{ID: docxID, Text: "只读文本"}},
		{"verify", payloads.DocVerifyPayload{ID: docxID, Contains: []string{"只读文本"}}},
	}
	for _, rd := range reads {
		t.Run(rd.action, func(t *testing.T) {
			rp, err := callServiceWithToken(srv.WsURL(), "trace-ro", "test", "", rd.action, rd.input)
			if err != nil {
				t.Fatal(err)
			}
			if !rp.OK {
				t.Fatalf("只读 %s 不该要求能力: %s", rd.action, rp.Error)
			}
		})
	}
}
