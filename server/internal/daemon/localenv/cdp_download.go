package localenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

// CDPDownloadLanding is one completed Chrome download observed over CDP.
type CDPDownloadLanding struct {
	GUID              string `json:"guid"`
	URL               string `json:"url,omitempty"`
	SuggestedFilename string `json:"suggestedFilename,omitempty"`
	Path              string `json:"path"`
	Bytes             int64  `json:"bytes"`
	SHA256            string `json:"sha256"`
	State             string `json:"state"`
	CompletedAt       string `json:"completedAt"` // RFC3339 Asia/Shanghai wall clock not required; UTC ok
}

var (
	downloadLandingsMu sync.Mutex
	lastDownloadLanding *CDPDownloadLanding
)

// LastDownloadLanding returns the most recent completed download observed by
// CDPClickRef when the click target looked like a download control.
func LastDownloadLanding() *CDPDownloadLanding {
	downloadLandingsMu.Lock()
	defer downloadLandingsMu.Unlock()
	if lastDownloadLanding == nil {
		return nil
	}
	cp := *lastDownloadLanding
	return &cp
}

// KokoDownloadsDir is the Multica-managed directory Chrome is steered to via
// Browser.setDownloadBehavior for observable file landing.
func KokoDownloadsDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "/tmp"
	}
	return filepath.Join(home, ".multica", "koko-downloads")
}

func ensureKokoDownloadsDir() (string, error) {
	dir := KokoDownloadsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func looksLikeDownloadControl(name, text string) bool {
	s := strings.ToLower(strings.TrimSpace(name + " " + text))
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	needles := []string{
		"download", "다운로드", "다운", "下载", "下載", "excel", "csv", "xlsx",
		"내보내기", "export", "저장",
	}
	for _, n := range needles {
		if strings.Contains(s, strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, strings.ToLower(n))) {
			return true
		}
	}
	return false
}

type cdpEvent struct {
	Method    string
	Params    json.RawMessage
	SessionID string
}

func (c *cdpConn) enableEvents() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.events == nil {
		c.events = make(chan cdpEvent, 64)
	}
}

func (c *cdpConn) nextEvent(ctx context.Context) (cdpEvent, bool) {
	select {
	case <-ctx.Done():
		return cdpEvent{}, false
	case <-c.closed:
		return cdpEvent{}, false
	case ev, ok := <-c.events:
		return ev, ok
	}
}

// errDownloadNotObserved means the click was dispatched but no completed
// download file was seen under the watched directories within the wait window.
var errDownloadNotObserved = errors.New("download not observed")

// CDPClickRef clicks ref and, when the control looks like a download action,
// arms Browser.setDownloadBehavior (steered to ~/Downloads), waits briefly for
// a completed download, and records the landing (LastDownloadLanding +
// ~/.multica/koko-downloads/last-download.json). Observation timeout does not
// fail the click — DomCUA downloadMedia must stay a successful click.
func (d *ChromeDiscovery) CDPClickRef(ctx context.Context, port int, targetID, ref string, double bool) error {
	snap, err := d.CDPSnapshotTab(ctx, port, targetID)
	if err != nil {
		return err
	}
	var el *CDPElement
	for i := range snap.Elements {
		if snap.Elements[i].Ref == ref {
			el = &snap.Elements[i]
			break
		}
	}
	if el == nil {
		return fmt.Errorf("%w: unknown ref %s", ErrChromeCDPCommand, ref)
	}
	x, y := el.X+el.Width/2, el.Y+el.Height/2
	if !looksLikeDownloadControl(el.Name, el.Text) {
		return d.CDPClickAt(ctx, port, targetID, x, y, double)
	}
	_, err = d.CDPClickRefAwaitDownload(ctx, port, targetID, *el, double)
	if err != nil && errors.Is(err, errDownloadNotObserved) {
		return nil
	}
	return err
}

// CDPClickRefAwaitDownload clicks a known download-like element and waits for
// Browser.downloadProgress state=completed (or a new file under ~/Downloads).
func (d *ChromeDiscovery) CDPClickRefAwaitDownload(ctx context.Context, port int, targetID string, el CDPElement, double bool) (*CDPDownloadLanding, error) {
	metaDir, err := ensureKokoDownloadsDir()
	if err != nil {
		return nil, err
	}
	// Steer Chrome to the user's Downloads directory — the proven proxy-3 /
	// host mapping. A custom ~/.multica/koko-downloads path previously made
	// Coupang's download click produce no browser download and no OK dialog.
	userDownloads := filepath.Join(userHomeDir(), "Downloads")
	if err := os.MkdirAll(userDownloads, 0o755); err != nil {
		return nil, err
	}
	beforeKoko, _ := os.ReadDir(metaDir)
	beforeUser, _ := os.ReadDir(userDownloads)
	clearDownloadLanding()

	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	conn, err := dialCDP(ctx, port, d.deps.client)
	if err != nil {
		return nil, err
	}
	defer conn.close()
	conn.enableEvents()

	sessionID, err := conn.attachPage(ctx, targetID)
	if err != nil {
		return nil, err
	}
	// Browser-domain only. Do not call Page.setDownloadBehavior — it is
	// deprecated and can interfere with the page's own download UX.
	_, _ = conn.call(ctx, "Browser.setDownloadBehavior", map[string]any{
		"behavior":      "allow",
		"downloadPath":  userDownloads,
		"eventsEnabled": true,
	})

	count := 1
	if double {
		count = 2
	}
	x, y := el.X+el.Width/2, el.Y+el.Height/2
	for i := 0; i < count; i++ {
		for _, typ := range []string{"mousePressed", "mouseReleased"} {
			_, err = conn.sessionCall(ctx, sessionID, "Input.dispatchMouseEvent", map[string]any{
				"type": typ, "x": x, "y": y, "button": "left", "clickCount": i + 1,
			})
			if err != nil {
				return nil, err
			}
		}
	}

	deadline := time.Now().Add(20 * time.Second)
	var begin struct {
		GUID              string `json:"guid"`
		URL               string `json:"url"`
		SuggestedFilename string `json:"suggestedFilename"`
	}
	var progress struct {
		GUID          string  `json:"guid"`
		TotalBytes    float64 `json:"totalBytes"`
		ReceivedBytes float64 `json:"receivedBytes"`
		State         string  `json:"state"`
	}
	gotBegin, gotComplete := false, false
	for time.Now().Before(deadline) {
		waitCtx, waitCancel := context.WithTimeout(ctx, 500*time.Millisecond)
		ev, ok := conn.nextEvent(waitCtx)
		waitCancel()
		if ok {
			switch ev.Method {
			case "Browser.downloadWillBegin", "Page.downloadWillBegin":
				_ = json.Unmarshal(ev.Params, &begin)
				gotBegin = true
			case "Browser.downloadProgress", "Page.downloadProgress":
				_ = json.Unmarshal(ev.Params, &progress)
				if progress.State == "completed" {
					gotComplete = true
				}
				if progress.State == "canceled" {
					return nil, fmt.Errorf("%w: download canceled", ErrChromeCDPCommand)
				}
			}
		}
		if landing := observeLanding(metaDir, beforeKoko, userDownloads, beforeUser, begin); landing != nil {
			recordDownloadLanding(landing)
			return landing, nil
		}
		if gotComplete {
			if landing := observeLanding(metaDir, beforeKoko, userDownloads, beforeUser, begin); landing != nil {
				recordDownloadLanding(landing)
				return landing, nil
			}
			if gotBegin && begin.SuggestedFilename != "" {
				for _, base := range []string{userDownloads, metaDir} {
					candidate := filepath.Join(base, begin.SuggestedFilename)
					if landing := fileLandingFromPath(candidate, begin.GUID, begin.URL, begin.SuggestedFilename); landing != nil {
						recordDownloadLanding(landing)
						return landing, nil
					}
				}
			}
		}
		if !ok {
			time.Sleep(150 * time.Millisecond)
		}
	}
	return nil, fmt.Errorf("%w under %s", errDownloadNotObserved, userDownloads)
}

func userHomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "/tmp"
	}
	return home
}

func clearDownloadLanding() {
	downloadLandingsMu.Lock()
	lastDownloadLanding = nil
	downloadLandingsMu.Unlock()
}

func observeLanding(kokoDir string, beforeKoko []os.DirEntry, userDir string, beforeUser []os.DirEntry, begin struct {
	GUID              string `json:"guid"`
	URL               string `json:"url"`
	SuggestedFilename string `json:"suggestedFilename"`
}) *CDPDownloadLanding {
	if landing := findNewDownloadFile(kokoDir, beforeKoko, begin.SuggestedFilename); landing != nil {
		if begin.GUID != "" {
			landing.GUID = begin.GUID
			landing.URL = begin.URL
		}
		return landing
	}
	if landing := findNewDownloadFile(userDir, beforeUser, begin.SuggestedFilename); landing != nil {
		if begin.GUID != "" {
			landing.GUID = begin.GUID
			landing.URL = begin.URL
		}
		return landing
	}
	return nil
}

func findNewDownloadFile(dir string, before []os.DirEntry, suggested string) *CDPDownloadLanding {
	after, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	beforeSet := map[string]bool{}
	for _, e := range before {
		beforeSet[e.Name()] = true
	}
	var newest string
	var newestMod time.Time
	for _, e := range after {
		name := e.Name()
		if name == "last-download.json" || strings.HasSuffix(name, ".crdownload") || strings.HasPrefix(name, ".") {
			continue
		}
		if beforeSet[name] && (suggested == "" || name != suggested) {
			continue
		}
		info, err := e.Info()
		if err != nil || info.IsDir() || info.Size() == 0 {
			continue
		}
		if suggested != "" && name == suggested {
			return fileLandingFromPath(filepath.Join(dir, name), "", "", suggested)
		}
		if !beforeSet[name] && (newest == "" || info.ModTime().After(newestMod)) {
			newest = name
			newestMod = info.ModTime()
		}
	}
	if newest != "" {
		return fileLandingFromPath(filepath.Join(dir, newest), "", "", newest)
	}
	return nil
}

func fileLandingFromPath(path, guid, url, suggested string) *CDPDownloadLanding {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return nil
	}
	sum := sha256.Sum256(data)
	if suggested == "" {
		suggested = filepath.Base(path)
	}
	return &CDPDownloadLanding{
		GUID:              guid,
		URL:               url,
		SuggestedFilename: suggested,
		Path:              path,
		Bytes:             int64(len(data)),
		SHA256:            hex.EncodeToString(sum[:]),
		State:             "completed",
		CompletedAt:       time.Now().UTC().Format(time.RFC3339),
	}
}

func recordDownloadLanding(landing *CDPDownloadLanding) {
	if landing == nil {
		return
	}
	downloadLandingsMu.Lock()
	cp := *landing
	lastDownloadLanding = &cp
	downloadLandingsMu.Unlock()
	dir, err := ensureKokoDownloadsDir()
	if err != nil {
		return
	}
	raw, _ := json.MarshalIndent(landing, "", "  ")
	_ = os.WriteFile(filepath.Join(dir, "last-download.json"), append(raw, '\n'), 0o600)
}
