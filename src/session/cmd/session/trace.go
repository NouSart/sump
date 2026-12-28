package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"strings"
	"time"

	"github.com/NouSart/sump/session/store"
)

func trace(ctx context.Context, args []string, dst io.Writer) error {
	fs := flag.NewFlagSet("trace", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	db := fs.String("db", "", "只读会话库路径")
	work := fs.String("work", "", "工作编号")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || strings.TrimSpace(*work) == "" || strings.TrimSpace(*db) == "" {
		return errors.New("用法 session trace -db <本机会话库> -work <工作编号>")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	result, err := store.ReadWorkTrace(ctx, *db, *work)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(dst)
	enc.SetIndent("", "  ")
	if err := enc.Encode(result); err != nil {
		return errors.New("未能完整输出追踪记录")
	}
	return nil
}
