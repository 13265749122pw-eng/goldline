package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"
	"time"

	"goldline/hltrack"
)

// runHLTrack studies a Hyperliquid address through the public, read-only info
// API and WebSocket. It never places or cancels orders.
func runHLTrack(args []string) error {
	fs := flag.NewFlagSet("hltrack", flag.ExitOnError)
	user := fs.String("user", "0x1cb5c56375c97f88f6e4edc5987c81ea22043417", "要跟踪的 Hyperliquid 地址")
	days := fs.Int("days", 90, "历史分析: 拉取最近多少天的成交")
	watch := fs.Bool("watch", false, "实时跟踪: 打印新挂单、撤单、成交和仓位变化 (Ctrl+C 退出)")
	poll := fs.Duration("poll", 15*time.Second, "实时跟踪时轮询持仓的间隔")
	duration := fs.Duration("for", 0, "实时跟踪多久后自动退出，例如 10m；0 表示一直运行")
	fs.Parse(args)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *duration > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, *duration)
		defer stop()
	}
	logf := logLine
	c := hltrack.NewClient()

	if *watch {
		logf("实时跟踪 %s (只读)", *user)
		return hltrack.Watch(ctx, c, *user, *poll, logf)
	}
	s, err := hltrack.Load(ctx, c, *user, *days, logf)
	if err != nil {
		return err
	}
	hltrack.Report(os.Stdout, s)
	return nil
}
