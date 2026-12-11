package protocol

// Category D — files 服务单归属类型（下一步迁出）。
var exportsSingleFiles = map[string]bool{
	"FileSavePayload":     true,
	"FileSaveResult":      true,
	"FileFetchPayload":    true,
	"FileFetchResult":     true,
	"FileReadPayload":     true,
	"FileReadResult":      true,
	"FileWriteEdit":       true,
	"FileWritePayload":    true,
	"FileWriteResult":     true,
	"WordEditOperation":   true,
	"FileWordEditPayload": true,
	"FileWordEditResult":  true,
	"DocOutlinePayload":   true,
	"DocNode":             true,
	"DocOutlineResult":    true,
	"DocReadPayload":      true,
	"DocReadResult":       true,
	"DocFindPayload":      true,
	"DocMatch":            true,
	"DocFindResult":       true,
	"DocPatchOp":          true,
	"DocPatchPayload":     true,
	"DocDiff":             true,
	"DocPatchResult":      true,
	"DocVerifyPayload":    true,
	"DocVerifyResult":     true,
	"PptEditOperation":    true,
	"FilePptEditPayload":  true,
	"FilePptEditResult":   true,
	"PdfEditOperation":    true,
	"FilePdfEditPayload":  true,
	"FilePdfEditResult":   true,
}

func init() {
	registerCategory("single-files", exportsSingleFiles)
}