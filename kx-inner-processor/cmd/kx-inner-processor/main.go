// kx-inner-processor：实时处理网关写入 TDengine 的炉台数据，按工步号给每行补上内部炉次号、内部晶编号、是否首棒。
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"gopkg.in/natefinch/lumberjack.v2"

	"kx-inner-processor/internal/config"
	"kx-inner-processor/internal/processor"
)

// version 在构建时通过 -ldflags "-X main.version=..." 注入
var version = "dev"

// 日志文件滚动参数
const (
	logMaxSizeMB  = 100
	logMaxBackups = 30
	logMaxAgeDays = 30
)

func main() {
	configPath := flag.String("config", defaultConfigPath(), "配置文件路径")
	rebuild := flag.Bool("rebuild", false, "忽略已有进度，全部子表从 start_from 起重算（改了规则后用）")
	dryRun := flag.Bool("dry-run", false, "只读试算：从 start_from 起算到最新数据，日志里列出换炉、换晶，不加列、不回写，算完退出")
	showVersion := flag.Bool("version", false, "打印版本号")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(2)
	}

	log, closeLog := newLogger(cfg.Log)
	defer closeLog()
	log.Info("kx-inner-processor 启动", "version", version, "config", *configPath)

	p, err := processor.New(cfg, log, processor.Options{Rebuild: *rebuild, DryRun: *dryRun})
	if err != nil {
		log.Error("启动失败", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := p.Run(ctx); err != nil {
		log.Error("启动失败", "error", err)
		os.Exit(1)
	}
}

// defaultConfigPath 默认读取程序同目录下的 config.yaml。
func defaultConfigPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "config.yaml"
	}
	return filepath.Join(filepath.Dir(exe), "config.yaml")
}

func newLogger(cfg config.Log) (*slog.Logger, func()) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(strings.ToUpper(cfg.Level))); err != nil {
		level = slog.LevelInfo
	}
	var out io.Writer = os.Stdout
	closeLog := func() {}
	if cfg.File != "" {
		file := &lumberjack.Logger{Filename: cfg.File, MaxSize: logMaxSizeMB, MaxBackups: logMaxBackups, MaxAge: logMaxAgeDays, LocalTime: true}
		out = io.MultiWriter(os.Stdout, file)
		closeLog = func() { _ = file.Close() }
	}
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level})), closeLog
}
