package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/NouSart/sump/l1check"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("l1check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("db", "data/shell.db", "shell 私有库路径（只读打开）")
	baselineID := fs.String("baseline", "", "spawn_baselines.baseline_id")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "l1check: 不接受位置参数")
		return 2
	}
	if !l1check.Supported() {
		return emit(stdout, stderr, l1check.Query(nil))
	}

	var baseline *l1check.Baseline
	if id := strings.TrimSpace(*baselineID); id != "" {
		reader, err := l1check.OpenBaselineReader(*dbPath)
		if err != nil {
			fmt.Fprintf(stderr, "l1check: %v\n", err)
			return 1
		}
		defer reader.Close()
		b, found, err := reader.LookupBaseline(id)
		if err != nil {
			fmt.Fprintf(stderr, "l1check: 读取基线 %s 失败: %v\n", id, err)
			return 1
		}
		if found {
			baseline = &b
		}
	}
	return emit(stdout, stderr, l1check.Query(baseline))
}

func emit(stdout, stderr io.Writer, result l1check.Result) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(result); err != nil {
		fmt.Fprintf(stderr, "l1check: 输出结果失败: %v\n", err)
		return 1
	}
	return 0
}
