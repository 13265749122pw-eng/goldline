package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"goldline/trader"
)

// runSwing runs the swing breakout trader on the symbols of a config file.
func runSwing(args []string) error {
	fs := flag.NewFlagSet("swing", flag.ExitOnError)
	path := fs.String("config", "config/swing.yaml", "配置文件")
	live := fs.Bool("live", false, "真实下单；不加时只模拟，不向币安发送任何订单")
	duration := fs.Duration("for", 0, "运行多久后自动退出，例如 10m；0 表示一直运行 (Ctrl+C 退出)")
	fs.Parse(args)

	cfg, err := trader.LoadConfig(*path)
	if err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *duration > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, *duration)
		defer stop()
	}

	t := &trader.Trader{
		Cfg:  cfg,
		Live: *live,
		Logf: logLine, // console and var/log/goldline-<date>.log
	}
	return t.Run(ctx)
}
