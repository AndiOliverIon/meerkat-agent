//go:build linux

package inspect

import "testing"

func TestParseStatHandlesNamesWithBrackets(t *testing.T) {
	got, ok := parseStat("42 (a (b) c) S 1 1 1 0 -1 0 0 0 0 0 150 50 0 0 20 0 1 0 5 0 0")
	if !ok || got.name != "a (b) c" || got.cpuSeconds != 2 {
		t.Fatalf("parseStat = %#v, %v", got, ok)
	}
}

func TestServiceNameFromGroup(t *testing.T) {
	got := serviceOf.FindStringSubmatch("0::/system.slice/system-api.slice/api@prod.service\n")
	if got == nil || got[1] != "api@prod" {
		t.Fatalf("service = %v", got)
	}
}
