//go:build darwin

package collect

import "testing"

func TestParseDarwinCPUUsesTheSecondReading(t *testing.T) {
	if _, ok := parseDarwinCPU("CPU usage: 5.0% user, 5.0% sys, 90.0% idle\n"); ok {
		t.Fatal("a single reading is an average since start and must not be used")
	}
	got, ok := parseDarwinCPU("CPU usage: 5.0% user, 5.0% sys, 90.0% idle\nCPU usage: 20.0% user, 5.0% sys, 75.0% idle\n")
	if !ok || got != 25 {
		t.Fatalf("parseDarwinCPU = %v, %v; want 25", got, ok)
	}
}

func TestParseDarwinMemory(t *testing.T) {
	got, ok := parseDarwinMemory("Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages wired down:  10.\nPages purgeable:  5.\nAnonymous pages:  20.\nPages occupied by compressor:  1.\n")
	if !ok || got != 26*16384 {
		t.Fatalf("parseDarwinMemory = %v, %v", got, ok)
	}
	if _, ok := parseDarwinMemory("page size of 16384 bytes\nPages wired down: 10.\n"); ok {
		t.Fatal("incomplete counters must not become a value")
	}
}
