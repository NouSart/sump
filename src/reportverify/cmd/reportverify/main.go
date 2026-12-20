package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/NouSart/sump/reportverify"
)

const resultSchema = "sump.reportverify.result.v1"

type summary struct {
	Total              int `json:"total"`
	Passed             int `json:"passed"`
	UnsignedOrLegacy   int `json:"unsigned_or_legacy"`
	EvidenceIncomplete int `json:"evidence_incomplete"`
	Unknown            int `json:"unknown"`
	Invalid            int `json:"invalid"`
}

type output struct {
	Schema                 string                `json:"schema"`
	TrustedKeyFingerprints []string              `json:"trusted_key_fingerprints"`
	Results                []reportverify.Result `json:"results"`
	Summary                summary               `json:"summary"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("reportverify", flag.ContinueOnError)
	flags.SetOutput(stderr)
	exportPath := flags.String("export", "", "只读回执导出 JSON 路径；- 表示从 stdin 读取")
	keysPath := flags.String("keys", "", "账本外可信候选公钥 JSON 路径")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "reportverify: 不接受位置参数，只能使用 -export 与 -keys")
		return 2
	}
	if *exportPath == "" || *keysPath == "" {
		fmt.Fprintln(stderr, "reportverify: 必须显式同时提供 -export 与 -keys")
		return 2
	}

	keysRaw, err := os.ReadFile(*keysPath)
	if err != nil {
		fmt.Fprintf(stderr, "reportverify: 读取可信公钥文件失败: %v\n", err)
		return 2
	}
	root, err := reportverify.ParseTrustedKeys(keysRaw)
	if err != nil {
		fmt.Fprintf(stderr, "reportverify: %v\n", err)
		return 2
	}

	var exportRaw []byte
	if *exportPath == "-" {
		exportRaw, err = io.ReadAll(stdin)
	} else {
		exportRaw, err = os.ReadFile(*exportPath)
	}
	if err != nil {
		fmt.Fprintf(stderr, "reportverify: 读取回执导出失败: %v\n", err)
		return 2
	}
	receipts, err := reportverify.ParseExport(exportRaw)
	if err != nil {
		fmt.Fprintf(stderr, "reportverify: %v\n", err)
		return 2
	}

	results := make([]reportverify.Result, 0, len(receipts))
	counts := summary{Total: len(receipts)}
	for _, receipt := range receipts {
		result := reportverify.VerifyReceipt(receipt, root)
		results = append(results, result)
		switch result.Class {
		case reportverify.ClassPassed:
			counts.Passed++
		case reportverify.ClassUnsignedOrLegacy:
			counts.UnsignedOrLegacy++
		case reportverify.ClassEvidenceIncomplete:
			counts.EvidenceIncomplete++
		case reportverify.ClassUnknown:
			counts.Unknown++
		case reportverify.ClassInvalid:
			counts.Invalid++
		default:
			counts.Invalid++
		}
	}

	document := output{
		Schema:                 resultSchema,
		TrustedKeyFingerprints: root.Fingerprints(),
		Results:                results,
		Summary:                counts,
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(document); err != nil {
		fmt.Fprintf(stderr, "reportverify: 写出结果失败: %v\n", err)
		return 2
	}

	if counts.Total == 0 {
		fmt.Fprintln(stderr, "reportverify: 导出中没有回执，不能视为通过")
		return 1
	}
	if counts.Passed != counts.Total {
		fmt.Fprintf(stderr, "reportverify: %d/%d 条回执通过，存在未通过项\n", counts.Passed, counts.Total)
		return 1
	}
	return 0
}
