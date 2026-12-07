package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// The program's log lines go to the console and are appended to a local file,
// one per day: var/log/goldline-2026-12-07.log (GOLDLINE_LOG_DIR changes the
// directory, "off" disables the file). Writes are synchronous, so nothing is
// lost when the program exits; a crash (panic) is also written to the file of
// the day the program started.

var logFile = &dailyFile{}

type dailyFile struct {
	mu     sync.Mutex
	dir    string // empty: no file
	day    string
	f      *os.File
	failed bool // an error was already reported
}

// openLogFile starts the log file; header describes the run.
func openLogFile() {
	dir := os.Getenv("GOLDLINE_LOG_DIR")
	if strings.EqualFold(dir, "off") {
		return
	}
	if dir == "" {
		dir = filepath.Join("var", "log")
	}
	logFile.dir = dir
	logFile.mu.Lock()
	defer logFile.mu.Unlock()
	logFile.rotate()
	if logFile.f != nil {
		debug.SetCrashOutput(logFile.f, debug.CrashOptions{})
	}
}

// rotate opens the file of today, writing a header line; d.mu is held.
func (d *dailyFile) rotate() {
	today := time.Now().Format("2006-01-02")
	if d.f != nil && d.day == today {
		return
	}
	if d.f != nil {
		d.f.Close()
		d.f = nil
	}
	d.day = today
	path := filepath.Join(d.dir, "goldline-"+today+".log")
	err := os.MkdirAll(d.dir, 0o755)
	if err == nil {
		d.f, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	}
	if err != nil {
		if !d.failed {
			d.failed = true
			fmt.Fprintf(os.Stderr, "日志文件 %s 打不开，只输出到控制台: %v\n", path, err)
		}
		return
	}
	fmt.Fprintf(d.f, "===== %s 启动 goldline %s (pid %d)\n",
		time.Now().Format("2006-01-02 15:04:05"), strings.Join(os.Args[1:], " "), os.Getpid())
}

func (d *dailyFile) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dir == "" {
		return len(p), nil
	}
	d.rotate()
	if d.f == nil {
		return len(p), nil
	}
	if _, err := d.f.Write(p); err != nil && !d.failed {
		d.failed = true
		fmt.Fprintf(os.Stderr, "写日志文件失败，之后只输出到控制台: %v\n", err)
	}
	return len(p), nil
}

// tee writes to console and to the log file.
func tee(console io.Writer) io.Writer { return teeWriter{console} }

type teeWriter struct{ console io.Writer }

func (w teeWriter) Write(p []byte) (int, error) {
	n, err := w.console.Write(p)
	logFile.Write(p)
	return n, err
}

// logLine prints one timestamped log line to the console (stdout) and the file.
func logLine(format string, a ...any) {
	fmt.Fprintf(tee(os.Stdout), "%s %s\n", time.Now().Format("01-02 15:04:05"), fmt.Sprintf(format, a...))
}
