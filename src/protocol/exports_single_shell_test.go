package protocol

// Category D — shell 服务单归属类型（下一步迁出）。
var exportsSingleShell = map[string]bool{
	"ShellRunPayload": true,
	"ShellRunResult":  true,
	"ShellEventData":  true,
}

func init() {
	registerCategory("single-shell", exportsSingleShell)
}