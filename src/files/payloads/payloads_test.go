package payloads

import (
	"reflect"
	"testing"

	"github.com/NouSart/sump/protocol"
)

// TestPayloadsRoundTrip 验证 files 线载荷的编解码保真（msgpack 键、零值与可选字段语义都不变）。
//
// 用例从 src/protocol/payloads_test.go 的 TestAuxPayloadsRoundTrip 原样搬来（断言不减弱），
// 类型迁到本包后仍要能编解码回同一个值；另补了几个原表里没覆盖到的入参载荷（DocOutline/DocRead/
// DocFind/DocVerify 的 payload 与 DocVerifyResult）。
func TestPayloadsRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		in   any
		out  any
	}{
		{"fileFetch", FileFetchPayload{ID: "01J"}, &FileFetchPayload{}},
		{"fileFetchResult", FileFetchResult{ID: "01J", Filename: "a.pdf", Mime: "application/pdf", Data: "AA==", Size: 1}, &FileFetchResult{}},
		{"fileWrite", FileWritePayload{ID: "01J", Sheet: "Sheet1", Edits: []FileWriteEdit{{Cell: "A1", Value: "姓名"}, {Cell: "B2", Value: "30"}}}, &FileWritePayload{}},
		{"fileWriteResult", FileWriteResult{ID: "01J", Sheet: "Sheet1", Updated: 2}, &FileWriteResult{}},
		{"fileWordEdit", FileWordEditPayload{ID: "01J", Operations: []WordEditOperation{{Op: "replace", Old: "旧", New: "新"}}}, &FileWordEditPayload{}},
		{"fileWordEditResult", FileWordEditResult{ID: "01J", Replaced: 1}, &FileWordEditResult{}},
		{"filePptEdit", FilePptEditPayload{ID: "01J", Operations: []PptEditOperation{{Op: "replace", Old: "旧标题", New: "新标题"}}}, &FilePptEditPayload{}},
		{"filePptEditResult", FilePptEditResult{ID: "01J", Replaced: 1}, &FilePptEditResult{}},
		{"filePdfEdit", FilePdfEditPayload{ID: "01J", Operations: []PdfEditOperation{{Op: "rotate", Pages: "1-3", Degrees: 90}, {Op: "set_info", Properties: map[string]string{"title": "标题"}}}}, &FilePdfEditPayload{}},
		{"filePdfEditResult", FilePdfEditResult{ID: "01J", Applied: 2}, &FilePdfEditResult{}},
		{"docOutlinePayload", DocOutlinePayload{ID: "01J", Depth: 2}, &DocOutlinePayload{}},
		{"docOutline", DocOutlineResult{
			ID: "01J", DocKind: "docx", Digest: "d1", ExactDigest: "e1",
			Nodes: []DocNode{{ID: "body/p1", Type: "paragraph", Text: "原文", ExactAnchor: "a1"}},
		}, &DocOutlineResult{}},
		{"docReadPayload", DocReadPayload{ID: "01J", Node: "body/p1", Offset: 3, Limit: 100}, &DocReadPayload{}},
		{"docRead", DocReadResult{
			ID: "01J", DocKind: "docx", Digest: "d1", ExactDigest: "e1",
			Node: "body/p1", Text: "原文", Total: 2,
		}, &DocReadResult{}},
		{"docFindPayload", DocFindPayload{ID: "01J", Text: "原文", Node: "body/p1", Regex: true, Limit: 20}, &DocFindPayload{}},
		{"docFind", DocFindResult{
			ID: "01J", Digest: "d1", ExactDigest: "e1",
			Matches: []DocMatch{{Node: "body/p1", Run: "body/p1/r1", Start: 0, End: 2, Context: "原文", ExactAnchor: "a1"}},
		}, &DocFindResult{}},
		{"docPatch", DocPatchPayload{
			ID: "01J", Anchor: "d1", ExactAnchor: "e1",
			Operations: []DocPatchOp{{
				Op: "replace_text", Node: "body/p1", Range: &DocRange{Start: 0, End: 2},
				Text: "新文", Anchor: "a1", ExactAnchor: "e1",
			}},
		}, &DocPatchPayload{}},
		{"docPatchResult", DocPatchResult{
			ID: "01J", Applied: 1, Digest: "d2", ExactDigest: "e2",
			Diff: []DocDiff{{Op: "replace_text", Node: "body/p1", Before: "原文", After: "新文"}},
		}, &DocPatchResult{}},
		{"docVerifyPayload", DocVerifyPayload{
			ID: "01J", Digest: "d1", Contains: []string{"原文"}, NotContains: []string{"旧文"},
		}, &DocVerifyPayload{}},
		{"docVerifyResult", DocVerifyResult{ID: "01J", OK: false, Digest: "d1", Failures: []string{"缺少: 原文"}}, &DocVerifyResult{}},
	}
	for _, tc := range cases {
		raw, err := protocol.EncodePayload(tc.in)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if err := protocol.DecodeRaw(raw, tc.out); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !reflect.DeepEqual(tc.in, reflect.ValueOf(tc.out).Elem().Interface()) {
			t.Fatalf("%s 不符: %+v != %+v", tc.name, tc.in, tc.out)
		}
	}
}
