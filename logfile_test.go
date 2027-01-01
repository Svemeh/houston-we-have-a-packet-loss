package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLogFileAppendLoadAndPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "ping.jsonl")
	logFile, err := OpenLogFile[PingSample](path)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()

	now := time.Now().Truncate(time.Second)
	for minutesAgo := 10; minutesAgo >= 0; minutesAgo-- {
		sample := PingSample{Timestamp: now.Add(-time.Duration(minutesAgo) * time.Minute), Target: "1.1.1.1", RTTMs: 40}
		if err := logFile.Append(sample); err != nil {
			t.Fatal(err)
		}
	}

	recent, err := LoadSamplesSince[PingSample](path, now.Add(-5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 6 {
		t.Fatalf("loaded %d samples from the last 5 min, want 6", len(recent))
	}

	if err := logFile.Prune(now.Add(-2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Appends must still work after the file was swapped underneath.
	if err := logFile.Append(PingSample{Timestamp: now.Add(time.Second), Target: "1.1.1.1"}); err != nil {
		t.Fatal(err)
	}

	all, err := LoadSamplesSince[PingSample](path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 {
		t.Errorf("after prune + append: %d samples, want 4", len(all))
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error("prune left its temp file behind")
	}
}

func TestLoadSamplesSkipsCorruptLinesAndMissingFile(t *testing.T) {
	dir := t.TempDir()

	missing, err := LoadSamplesSince[PingSample](filepath.Join(dir, "nope.jsonl"), time.Time{})
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing file: got %d samples, err %v; want none, nil", len(missing), err)
	}

	path := filepath.Join(dir, "ping.jsonl")
	content := `{"timestamp":"2026-09-22T10:00:00Z","target":"1.1.1.1","rtt_ms":40,"lost":false}
{"timestamp":"2026-09-22T10:00:01Z","tar
{"timestamp":"2026-09-22T10:00:02Z","target":"1.1.1.1","lost":true}
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	samples, err := LoadSamplesSince[PingSample](path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 2 || !samples[1].Lost {
		t.Errorf("got %+v, want the two intact lines", samples)
	}
}

func TestPruneKeepsLinesAppendedDuringCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hops.jsonl")
	logFile, err := OpenLogFile[PingSample](path)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()

	now := time.Now().Truncate(time.Second)
	for minutesAgo := 10; minutesAgo >= 0; minutesAgo-- {
		if err := logFile.Append(PingSample{Timestamp: now.Add(-time.Duration(minutesAgo) * time.Minute), Target: "1.1.1.1"}); err != nil {
			t.Fatal(err)
		}
	}

	appendedDuringCopy := []time.Time{now.Add(time.Second), now.Add(2 * time.Second)}
	logFile.afterPruneCopy = func() {
		appended := make(chan error)
		go func() {
			for _, timestamp := range appendedDuringCopy {
				if err := logFile.Append(PingSample{Timestamp: timestamp, Target: "during-copy"}); err != nil {
					appended <- err
					return
				}
			}
			appended <- nil
		}()
		if err := <-appended; err != nil {
			t.Error(err)
		}
		if _, err := LoadSamplesSince[PingSample](path, time.Time{}); err != nil {
			t.Error(err)
		}
	}

	if err := logFile.Prune(now.Add(-2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := logFile.Append(PingSample{Timestamp: now.Add(3 * time.Second), Target: "after"}); err != nil {
		t.Fatal(err)
	}

	all, err := LoadSamplesSince[PingSample](path, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 6 {
		t.Fatalf("got %d samples, want 6", len(all))
	}
	for _, sample := range all {
		if sample.Timestamp.Before(now.Add(-2 * time.Minute)) {
			t.Errorf("old sample %v survived prune", sample.Timestamp)
		}
	}
	if all[3].Target != "during-copy" || all[4].Target != "during-copy" || all[5].Target != "after" {
		t.Errorf("tail = %q %q %q, want during-copy during-copy after", all[3].Target, all[4].Target, all[5].Target)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error("prune left its temp file behind")
	}
}

func TestScanLogTailKnowsWhenItWentFarEnoughBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	logFile, err := OpenLogFile[PingSample](path)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	now := time.Now()
	for secondsAgo := 100; secondsAgo > 0; secondsAgo-- {
		if err := logFile.Append(PingSample{Timestamp: now.Add(-time.Duration(secondsAgo) * time.Second), Target: "1.1.1.1"}); err != nil {
			t.Fatal(err)
		}
	}
	size, err := logFile.flushedSize()
	if err != nil {
		t.Fatal(err)
	}
	half := size / 2

	for _, c := range []struct {
		name       string
		secondsAgo float64
		tail       int64
		complete   bool
		count      int
	}{
		{"cutoff inside the tail", 10.5, half, true, 10},
		{"cutoff before the tail", 90.5, half, false, 49},
		{"nothing new enough", 0.5, half, true, 0},
		{"whole file", 200, readWholeFile, true, 100},
	} {
		samples, complete, err := scanLogTail[PingSample](path, now.Add(-time.Duration(c.secondsAgo*float64(time.Second))), c.tail)
		if err != nil {
			t.Fatal(err)
		}
		if complete != c.complete || len(samples) != c.count {
			t.Errorf("%s: %d samples, complete %v; want %d, %v", c.name, len(samples), complete, c.count, c.complete)
		}
	}
}
