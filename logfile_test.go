package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTeeToConsoleAndDailyFile(t *testing.T) {
	dir := t.TempDir()
	saved := logFile
	t.Cleanup(func() { logFile = saved })
	logFile = &dailyFile{dir: dir}

	var console bytes.Buffer
	tee(&console).Write([]byte("12-07 16:00:00 第一行\n"))
	tee(&console).Write([]byte("12-07 16:00:01 第二行\n"))
	if console.String() != "12-07 16:00:00 第一行\n12-07 16:00:01 第二行\n" {
		t.Errorf("console %q", console.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, "goldline-"+time.Now().Format("2006-01-02")+".log"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "===== ") || lines[2] != "12-07 16:00:01 第二行" {
		t.Errorf("file %q", b)
	}

	// another run appends to the same day's file
	logFile = &dailyFile{dir: dir}
	tee(&console).Write([]byte("再次启动\n"))
	b, _ = os.ReadFile(filepath.Join(dir, "goldline-"+time.Now().Format("2006-01-02")+".log"))
	if strings.Count(string(b), "===== ") != 2 || !strings.HasSuffix(string(b), "再次启动\n") {
		t.Errorf("appended file %q", b)
	}
}

func TestLogFileOff(t *testing.T) {
	saved := logFile
	t.Cleanup(func() { logFile = saved })
	logFile = &dailyFile{}
	t.Setenv("GOLDLINE_LOG_DIR", "off")
	openLogFile()
	if logFile.dir != "" || logFile.f != nil {
		t.Error("GOLDLINE_LOG_DIR=off still opens a file")
	}
}
