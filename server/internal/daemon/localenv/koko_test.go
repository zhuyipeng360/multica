package localenv

import "testing"

func TestParseKokoArgs(t *testing.T) {
	args := []string{
		"/Users/me/Library/Application Support/Koko/runtime/chrome/x/chrome/Google Chrome.app/Contents/MacOS/Google Chrome",
		"--user-data-dir=/Users/me/Library/Application Support/Koko/profiles-google-chrome/browser/proxy-3",
		"--remote-debugging-port=60262",
	}
	node, data, port, ok := parseKokoArgs(args)
	if !ok || node != "proxy-3" || port != 60262 || data == "" {
		t.Fatalf("parse: node=%q port=%d ok=%v data=%q", node, port, ok, data)
	}
	if _, _, _, ok := parseKokoArgs([]string{"chrome", "--remote-debugging-port=1"}); ok {
		t.Fatal("accepted non-koko profile")
	}
}

func TestKokoNodeFromName(t *testing.T) {
	if got := KokoNodeFromName("Koko KR node proxy-3"); got != "proxy-3" {
		t.Fatalf("got %q", got)
	}
	if got := KokoNodeFromName("System Google Chrome"); got != "" {
		t.Fatalf("got %q", got)
	}
}
