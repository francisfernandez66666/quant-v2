package eventstudy

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestBuildLabelsAndWriteArtifact 事件研究：标签装配/分层/离线产物落盘行为锁。
func TestBuildLabelsAndWriteArtifact(t *testing.T) {
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.Local)
	ev := Event{Strategy: "dragon", Code: "600000", Sector: "AI", Day: day, Score: 80}
	bars := []Bar{{Day: day, Close: 10}, {Day: day.Add(24 * time.Hour), Close: 10.5},
		{Day: day.Add(48 * time.Hour), Close: 11}, {Day: day.Add(72 * time.Hour), Close: 10.8},
		{Day: day.Add(96 * time.Hour), Close: 11.2}, {Day: day.Add(120 * time.Hour), Close: 11.5}}
	sec := []Bar{{Day: day, Close: 100}, {Day: day.Add(24 * time.Hour), Close: 101},
		{Day: day.Add(48 * time.Hour), Close: 102}, {Day: day.Add(72 * time.Hour), Close: 103},
		{Day: day.Add(96 * time.Hour), Close: 104}, {Day: day.Add(120 * time.Hour), Close: 105}}
	labels := BuildLabels([]Event{ev}, map[string][]Bar{"600000": bars}, map[string][]Bar{"AI": sec})
	if len(labels) != 1 {
		t.Fatalf("labels=%d", len(labels))
	}
	lb := labels[0]
	if lb.Fwd5 <= 0 || lb.Fwd5Excess >= lb.Fwd5 {
		t.Fatalf("forward excess wrong: %+v", lb)
	}
	dec := DecileTable(labels)
	if len(dec) != 10 {
		t.Fatalf("deciles=%d", len(dec))
	}
	dir := t.TempDir()
	path, err := WriteArtifact(dir, "dragon", "20261210", Report{
		Strategy: "dragon", Date: "20261210", N: len(labels), Labels: labels, Deciles: dec})
	if err != nil {
		t.Fatalf("write artifact: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "artifacts", "research", "dragon_20261210.json")); err != nil {
		t.Fatalf("artifact missing at %s: %v", path, err)
	}
}
