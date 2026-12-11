package protocol

// Category E：仓库里没有任何模块引用的导出类型。只列出，不删除。
var exportsUnused = map[string]bool{
	"A2AMessage":    true,
	"ActorRef":      true,
	"DocRange":      true,
	"ModelFeedback": true,
}

func init() {
	registerCategory("unused", exportsUnused)
}