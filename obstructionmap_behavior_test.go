package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var skMapTime = time.Unix(1793488467, 0)

func TestSkObstructionMapperRunStopsWithoutSaving(t *testing.T) {
	path := filepath.Join(t.TempDir(), "obstructionMap.json")
	mapper := LoadObstructionMapper(path, func() float64 { return 25 })
	mapper.MergeSlot(smallMap(map[int]float32{12: 1}), skMapTime) // dirty

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { mapper.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("Run saved on exit (%v); main owns the final save", err)
	}
	if err := mapper.Save(skMapTime); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the map was still dirty, Save should have written it: %v", err)
	}
}

func TestSkObstructionMapperSaveRetriesAfterAFailure(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	mapper := LoadObstructionMapper(filepath.Join(blocker, "obstructionMap.json"), func() float64 { return 25 })
	mapper.MergeSlot(smallMap(map[int]float32{12: 1}), skMapTime)

	if err := mapper.Save(skMapTime); err == nil {
		t.Fatal("saving under a regular file should fail")
	}
	if err := mapper.Save(skMapTime); err == nil {
		t.Error("second Save returned nil: the failed write was forgotten instead of retried")
	}
}

func TestSkObstructionMapperSavedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "obstructionMap.json")
	mapper := LoadObstructionMapper(path, func() float64 { return 25 })
	mapper.MergeSlot(smallMap(map[int]float32{12: 1, 13: 0.25}), skMapTime)
	if err := mapper.Save(skMapTime.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(raw), "}\n") {
		t.Errorf("file should end in a newline: %q", raw)
	}
	var saved struct {
		Version     int       `json:"version"`
		Rows        int       `json:"rows"`
		Cols        int       `json:"cols"`
		MaxThetaDeg float64   `json:"max_theta_deg"`
		Saved       time.Time `json:"saved"`
		Cells       []struct {
			I, C, O int
			S       float32
			T       int64
		} `json:"cells"`
	}
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Version != 1 || saved.Rows != 5 || saved.Cols != 5 || saved.MaxThetaDeg != 80 || !saved.Saved.Equal(skMapTime.Add(time.Minute)) || len(saved.Cells) != 2 {
		t.Fatalf("saved = %+v", saved)
	}
	want := map[int][3]float64{12: {1, 0, 1}, 13: {0, 1, 0.25}}
	for _, cell := range saved.Cells {
		w, ok := want[cell.I]
		if !ok || float64(cell.C) != w[0] || float64(cell.O) != w[1] || float64(cell.S) != w[2] || cell.T != skMapTime.Unix() {
			t.Errorf("saved cell %+v, want %v", cell, w)
		}
	}
}

func TestSkLoadObstructionMapperRejectsBadFiles(t *testing.T) {
	cases := []struct {
		name      string
		content   string
		wantRows  int
		wantCells string
	}{
		{"wrong version", `{"version":2,"rows":5,"cols":5,"max_theta_deg":80,"cells":[]}`, 0, ""},
		{"one row", `{"version":1,"rows":1,"cols":5,"max_theta_deg":80,"cells":[]}`, 0, ""},
		{"no columns", `{"version":1,"rows":5,"cols":0,"max_theta_deg":80,"cells":[]}`, 0, ""},
		{"no max theta", `{"version":1,"rows":5,"cols":5,"max_theta_deg":0,"cells":[]}`, 0, ""},
		{"cells outside the grid are skipped", `{"version":1,"rows":5,"cols":5,"max_theta_deg":80,"cells":[` +
			`{"i":-1,"c":1},{"i":25,"o":1},{"i":12,"c":1,"s":1},{"i":13,"o":2,"s":0}]}`, 5, "000000000000" + "12" + "00000000000"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "obstructionMap.json")
			if err := os.WriteFile(path, []byte(c.content), 0o644); err != nil {
				t.Fatal(err)
			}
			view := LoadObstructionMapper(path, func() float64 { return 25 }).View(skMapTime)
			if view.Rows != c.wantRows || view.Cells != c.wantCells {
				t.Errorf("view rows %d cells %q, want %d %q", view.Rows, view.Cells, c.wantRows, c.wantCells)
			}
		})
	}
}

func TestSkObserveReadKeepsTheLastLiveReading(t *testing.T) {
	mapper := testMapper(t)
	reading := smallMap(map[int]float32{12: 1, 13: 0})
	cases := []struct {
		name        string
		changed     []int
		at          time.Time
		checkAt     time.Time
		wantKnown   bool
		wantBlocked bool
	}{
		{"nothing read yet", nil, time.Time{}, skMapTime, false, false},
		{"blocked cell traced", []int{13}, skMapTime, skMapTime, true, true},
		{"a read with no new cells keeps it", []int{}, skMapTime.Add(time.Second), skMapTime.Add(time.Second), true, true},
		{"clear cell traced", []int{12}, skMapTime.Add(2 * time.Second), skMapTime.Add(2 * time.Second), true, false},
		{"any blocked cell in the batch wins", []int{12, 13}, skMapTime.Add(3 * time.Second), skMapTime.Add(3 * time.Second), true, true},
		{"exactly at the age limit", nil, time.Time{}, skMapTime.Add(3*time.Second + ObstructionLiveMaxAge), true, true},
		{"past the age limit", nil, time.Time{}, skMapTime.Add(3*time.Second + ObstructionLiveMaxAge + time.Nanosecond), false, false},
	}
	for _, c := range cases {
		if c.changed != nil {
			mapper.ObserveRead(reading, c.changed, c.at)
		}
		status := mapper.Status(c.checkAt)
		if status.LiveKnown != c.wantKnown || status.ObstructedNow != c.wantBlocked {
			t.Errorf("%s: live known %v blocked %v, want %v %v", c.name, status.LiveKnown, status.ObstructedNow, c.wantKnown, c.wantBlocked)
		}
		view := mapper.View(c.checkAt)
		if (view.ObstructedNow != nil) != c.wantKnown || (view.ObstructedNow != nil && *view.ObstructedNow != c.wantBlocked) {
			t.Errorf("%s: view obstructed_now %v", c.name, view.ObstructedNow)
		}
	}
}

func TestSkObstructionMapViewFields(t *testing.T) {
	floor := 26.44
	mapper := LoadObstructionMapper(filepath.Join(t.TempDir(), "m.json"), func() float64 { return floor })
	empty := mapper.View(skMapTime)
	if !empty.Enabled || empty.Rows != 0 || empty.Cells != "" || empty.FloorDeg != 26.4 || empty.MinCoverage != ObstructionMapMinCoverage || empty.Coverage != 0 || empty.Fraction != nil {
		t.Errorf("empty view = %+v", empty)
	}
	// Two of the nine cells above the floor traced.
	mapper.MergeSlot(smallMap(map[int]float32{12: 1, 13: 1}), skMapTime)
	view := mapper.View(skMapTime)
	if view.Coverage != 0.222 || view.Rows != 5 || view.Cols != 5 || view.MaxThetaDeg != 80 {
		t.Errorf("view = %+v, want coverage 0.222 on a 5x5, 80° grid", view)
	}
	raw, _ := json.Marshal(mapper.View(skMapTime))
	for _, key := range []string{`"obstruction_fraction":null`, `"obstructed_now":null`, `"enabled":true`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("JSON missing %s: %s", key, raw)
		}
	}
}

func TestSkDishMapViewThresholds(t *testing.T) {
	cases := []struct {
		snr  float32
		want byte
	}{
		{-1, '0'},
		{-0.01, '0'},
		{0, '2'},
		{ObstructedSNRBelow - 0.01, '2'},
		{ObstructedSNRBelow, '1'},
		{1, '1'},
	}
	for _, c := range cases {
		view := DishMapView(smallMap(map[int]float32{12: c.snr}))
		if view.Cells[12] != c.want || view.Rows != 5 || view.Cols != 5 || !view.Enabled || view.Fraction != nil || view.ObstructedNow != nil {
			t.Errorf("snr %v: cell %q, view %+v; want %q", c.snr, view.Cells[12], view, c.want)
		}
	}
}

func TestSkServingFloorBoundaries(t *testing.T) {
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	matched := func(at time.Time, elevation float64) ServingSlot {
		return ServingSlot{Start: at, Status: ServingMatched, Best: &ServingCandidate{ElevationDeg: elevation}}
	}
	cases := []struct {
		name      string
		slots     func() []ServingSlot
		wantOK    bool
		wantFloor float64
	}{
		{"exactly the minimum", func() []ServingSlot {
			var slots []ServingSlot
			for i := 0; i < ServingFloorMinSlots; i++ {
				slots = append(slots, matched(now.Add(-time.Minute), 30))
			}
			return slots
		}, true, 30},
		{"0.1th percentile of 2000 skips the two lowest", func() []ServingSlot {
			var slots []ServingSlot
			for i := 2000; i >= 1; i-- {
				slots = append(slots, matched(now.Add(-time.Minute), float64(i)))
			}
			return slots
		}, true, 3},
		{"slot exactly at the retention cutoff is dropped", func() []ServingSlot {
			var slots []ServingSlot
			for i := 0; i < ServingFloorMinSlots-1; i++ {
				slots = append(slots, matched(now.Add(-time.Minute), 30))
			}
			return append(slots, matched(now.Add(-LogRetention), 30))
		}, false, 0},
		{"slot just inside the retention cutoff counts", func() []ServingSlot {
			var slots []ServingSlot
			for i := 0; i < ServingFloorMinSlots-1; i++ {
				slots = append(slots, matched(now.Add(-time.Minute), 30))
			}
			return append(slots, matched(now.Add(-LogRetention+time.Second), 30))
		}, true, 30},
		{"error and few-pixel slots never count", func() []ServingSlot {
			var slots []ServingSlot
			for i := 0; i < ServingFloorMinSlots; i++ {
				slots = append(slots, ServingSlot{Start: now, Status: ServingFewPixels, Best: &ServingCandidate{ElevationDeg: 30}})
				slots = append(slots, ServingSlot{Start: now, Status: ServingError})
			}
			return slots
		}, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var floor servingFloor
			for _, slot := range c.slots() {
				floor.add(slot)
			}
			floorDeg, ok := floor.measure(now)
			if ok != c.wantOK || floorDeg != c.wantFloor {
				t.Errorf("measure = %v, %v; want %v, %v", floorDeg, ok, c.wantFloor, c.wantOK)
			}
		})
	}
}
