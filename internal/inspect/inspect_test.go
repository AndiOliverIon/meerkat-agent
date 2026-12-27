package inspect

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompareAddsUpProgramsAndIgnoresReusedNumbers(t *testing.T) {
	before := map[int]usage{1: {"api", 10, 0}, 2: {"api", 5, 0}, 3: {"old", 1, 0}}
	after := map[int]usage{1: {"api", 11, 1 << 30}, 2: {"api", 5.5, 1 << 30}, 3: {"new", 90, 1 << 29}, 4: {"late", 50, 0}}

	got := top(compare(before, after, 4), func(p Process) float64 { return p.CPUPercent })
	if len(got) != 1 || got[0].Name != "api" || got[0].CPUPercent != 37.5 || got[0].MemoryGB != 2 {
		t.Fatalf("busiest = %#v, want only api with 37.5%% and 2 GB", got)
	}
}

func TestParseGPU(t *testing.T) {
	got := parseGPU("NVIDIA RTX A1000 Laptop GPU, 7, 1024, 4096, 48\n")
	if got == nil || got.Percent != 7 || got.MemoryUsedGB != 1 || got.MemoryTotalGB != 4 || got.Celsius != 48 {
		t.Fatalf("parseGPU = %#v", got)
	}
	if parseGPU("NVIDIA, [N/A], 1, 2, 3") != nil {
		t.Fatal("a missing value must not become zero")
	}
}

func TestFoldersNamesTheRealPlaceAndRespectsClosedAndSkipped(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"a/deep/data", "secret/inside/data", "skipped/data"} {
		place := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(place), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(place, make([]byte, 60<<20), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := Search{Roots: []string{root}, Closed: []string{filepath.Join(root, "secret")},
		Skip: []string{filepath.Join(root, "skipped")}, Limit: 8, Longest: time.Minute}.Folders()

	names := map[string]bool{}
	for _, one := range got.Biggest {
		names[one.Path] = true
	}
	if !got.Complete || len(names) != 2 || !names[filepath.Join(root, "a/deep")] || !names[filepath.Join(root, "secret")] {
		t.Fatalf("folders = %#v", got)
	}
}
