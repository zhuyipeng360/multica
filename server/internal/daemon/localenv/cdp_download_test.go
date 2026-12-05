package localenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLooksLikeDownloadControl(t *testing.T) {
	cases := []struct {
		name, text string
		want       bool
	}{
		{"下 载", "", true},
		{"下载", "报告", true},
		{"Download", "Excel", true},
		{"다운로드", "", true},
		{"查询", "报告", false},
		{"OK", "确认", false},
	}
	for _, tc := range cases {
		if got := looksLikeDownloadControl(tc.name, tc.text); got != tc.want {
			t.Fatalf("looksLikeDownloadControl(%q,%q)=%v want %v", tc.name, tc.text, got, tc.want)
		}
	}
}

func TestFileLandingFromPathAndRecord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.xlsx")
	payload := []byte("pk\x03\x04-download-bridge-fixture")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	landing := fileLandingFromPath(path, "guid-1", "https://example.test/r.xlsx", "sample.xlsx")
	if landing == nil {
		t.Fatal("expected landing")
	}
	if landing.Bytes != int64(len(payload)) || landing.SHA256 == "" || landing.Path != path {
		t.Fatalf("bad landing: %#v", landing)
	}
	// Point KokoDownloadsDir via HOME so record writes last-download.json under temp.
	t.Setenv("HOME", dir)
	koko := filepath.Join(dir, ".multica", "koko-downloads")
	if err := os.MkdirAll(koko, 0o700); err != nil {
		t.Fatal(err)
	}
	recordDownloadLanding(landing)
	got := LastDownloadLanding()
	if got == nil || got.SHA256 != landing.SHA256 {
		t.Fatalf("LastDownloadLanding=%#v", got)
	}
	raw, err := os.ReadFile(filepath.Join(koko, "last-download.json"))
	if err != nil || len(raw) == 0 {
		t.Fatalf("last-download.json: %v %q", err, raw)
	}
}

func TestFindNewDownloadFile(t *testing.T) {
	dir := t.TempDir()
	before, _ := os.ReadDir(dir)
	path := filepath.Join(dir, "A017_report.xlsx")
	if err := os.WriteFile(path, []byte("xlsx-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	landing := findNewDownloadFile(dir, before, "A017_report.xlsx")
	if landing == nil || landing.Bytes != 10 {
		t.Fatalf("findNewDownloadFile: %#v", landing)
	}
}
