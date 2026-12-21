package main

import (
	"bytes"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// prLogBuffer collects log output; safe to read while a goroutine logs.
type prLogBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (logBuffer *prLogBuffer) Write(p []byte) (int, error) {
	logBuffer.mutex.Lock()
	defer logBuffer.mutex.Unlock()
	return logBuffer.buffer.Write(p)
}

func (logBuffer *prLogBuffer) String() string {
	logBuffer.mutex.Lock()
	defer logBuffer.mutex.Unlock()
	return logBuffer.buffer.String()
}

// prCaptureLog sends the standard logger to a buffer until the test ends.
func prCaptureLog(t *testing.T) *prLogBuffer {
	t.Helper()
	logBuffer := &prLogBuffer{}
	previousWriter, previousFlags := log.Writer(), log.Flags()
	log.SetOutput(logBuffer)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	})
	return logBuffer
}

// prCaptureFile swaps *target (os.Stdout or os.Stderr) for a pipe while fn
// runs, and returns what fn wrote.
func prCaptureFile(t *testing.T, target **os.File, fn func()) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := *target
	*target = writer
	output := make(chan string)
	go func() {
		data, _ := io.ReadAll(reader)
		output <- string(data)
	}()
	func() {
		defer func() { *target = previous }()
		fn()
	}()
	writer.Close()
	text := <-output
	reader.Close()
	return text
}

// prEventually polls condition every few ms until it holds or 2 s pass.
func prEventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// prWriteLog writes samples to a fresh JSONL log in dir and returns its path.
func prWriteLog[T Timestamped](t *testing.T, dir, name string, samples ...T) string {
	t.Helper()
	path := filepath.Join(dir, name)
	logFile, err := OpenLogFile[T](path)
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range samples {
		if err := logFile.Append(sample); err != nil {
			t.Fatal(err)
		}
	}
	if err := logFile.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// prOpenLog opens a log file for the code under test and closes it at cleanup,
// so Windows can remove the temp dir.
func prOpenLog[T Timestamped](t *testing.T, path string) *LogFile[T] {
	t.Helper()
	logFile, err := OpenLogFile[T](path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logFile.Close() })
	return logFile
}

// prReadLog reads a whole JSONL log back.
func prReadLog[T Timestamped](t *testing.T, path string) []T {
	t.Helper()
	samples, err := LoadSamplesSince[T](path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return samples
}

// prLines splits captured output into non-empty lines.
func prLines(text string) []string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimRight(line, "\r"); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}
