package protocol

// Category D — images 服务单归属类型（下一步迁出）。
var exportsSingleImages = map[string]bool{
	"ImageSavePayload":  true,
	"ImageSaveResult":   true,
	"ImageFetchPayload": true,
	"ImageFetchResult":  true,
}

func init() {
	registerCategory("single-images", exportsSingleImages)
}