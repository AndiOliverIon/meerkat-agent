//go:build darwin

package inspect

import "testing"

func TestParsePSNamesTheApp(t *testing.T) {
	got := parsePS("  10  1:02.50 2048 /Applications/Some App.app/Contents/Frameworks/Helper.app/Contents/MacOS/Helper\n  11 1:00:01.00 1024 /usr/libexec/tool\n")
	if got[10] != (usage{"Some App", 62.5, 2048 * 1024}) || got[11] != (usage{"tool", 3601, 1024 * 1024}) {
		t.Fatalf("parsePS = %#v", got)
	}
}
