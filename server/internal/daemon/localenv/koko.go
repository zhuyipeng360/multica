package localenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// BrowserKind distinguishes the default System Chrome profile from a Koko
// Korean-node Chrome that Multica may also drive over CDP.
type BrowserKind string

const (
	BrowserKindSystem BrowserKind = "system"
	BrowserKindKoko   BrowserKind = "koko"
)

// DiscoveredBrowser is one verified Chrome instance available this round.
// Port is rediscovered from live process args / DevTools every call (never
// cached across DiscoverAll invocations). Node is empty for System Chrome and
// the proxy id (e.g. "proxy-3") for Koko.
type DiscoveredBrowser struct {
	ID     string
	Name   string
	Kind   BrowserKind
	Node   string
	Port   int
	PID    int
	Source ChromeListSource
}

const kokoUserDataMarker = "/Library/Application Support/Koko/profiles-google-chrome/browser/"

// DiscoverAll returns the default System Chrome (when present) plus every
// live Koko node Chrome that currently exposes a loopback CDP endpoint.
// Each call rescans processes and re-probes ports; nothing is sticky.
func (d *ChromeDiscovery) DiscoverAll(ctx context.Context) ([]DiscoveredBrowser, error) {
	if !chromeSupported {
		return nil, ErrUnsupported
	}
	out := make([]DiscoveredBrowser, 0, 4)
	// System Chrome absence/unverified identity must not block Koko discovery.
	if sys, err := d.discoverSystemBrowser(ctx); err == nil {
		out = append(out, sys)
	} else if err != nil && ctx.Err() != nil {
		return nil, err
	}
	koko, err := d.discoverKokoBrowsers(ctx)
	if err != nil {
		return nil, err
	}
	out = append(out, koko...)
	return out, nil
}

func (d *ChromeDiscovery) discoverSystemBrowser(ctx context.Context) (DiscoveredBrowser, error) {
	session, err := d.findChrome(ctx)
	if err != nil {
		return DiscoveredBrowser{}, err
	}
	source := ChromeListSourceJXA
	if session.port > 0 {
		source = ChromeListSourceCDP
	}
	return DiscoveredBrowser{
		ID: session.id, Name: "System Google Chrome", Kind: BrowserKindSystem,
		Port: session.port, PID: session.pid, Source: source,
	}, nil
}

func (d *ChromeDiscovery) discoverKokoBrowsers(ctx context.Context) ([]DiscoveredBrowser, error) {
	if d.deps.listPIDs == nil {
		return nil, nil
	}
	pids, err := d.deps.listPIDs(ctx)
	if err != nil {
		return nil, err
	}
	seenNode := map[string]bool{}
	out := make([]DiscoveredBrowser, 0)
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		proc, err := d.deps.process(ctx, pid)
		if err != nil || !isKokoChrome(proc, pid, d.deps.uid()) {
			continue
		}
		if !d.deps.identity(ctx, proc) {
			continue
		}
		node, userData, port, ok := parseKokoArgs(proc.args)
		if !ok || seenNode[node] {
			continue
		}
		if !d.deps.listener(ctx, pid, port) || !probeCDPWithClient(ctx, port, d.deps.client) {
			continue
		}
		// Re-check identity after the network probe.
		if !d.deps.identity(ctx, proc) {
			continue
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("koko:%s:%d:%d", node, proc.pid, proc.start)))
		id := "koko:" + hex.EncodeToString(sum[:16])
		_ = userData
		seenNode[node] = true
		out = append(out, DiscoveredBrowser{
			ID: id, Name: "Koko KR node " + node, Kind: BrowserKindKoko, Node: node,
			Port: port, PID: pid, Source: ChromeListSourceCDP,
		})
	}
	return out, nil
}

func isKokoChrome(p chromeProcess, pid, uid int) bool {
	if p.pid != pid || p.uid != uid || p.start == 0 || len(p.args) == 0 ||
		!filepath.IsAbs(p.exe) || !strings.HasSuffix(p.exe, "/Google Chrome.app/Contents/MacOS/Google Chrome") {
		return false
	}
	for _, arg := range p.args[1:] {
		if arg == "--type" || strings.HasPrefix(arg, "--type=") {
			return false
		}
	}
	_, _, _, ok := parseKokoArgs(p.args)
	return ok
}

func parseKokoArgs(args []string) (node, userData string, port int, ok bool) {
	var dataDir string
	port, _, portOK := chromeDebugPort(args)
	if !portOK || port < 1 {
		return "", "", 0, false
	}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--user-data-dir":
			if i+1 >= len(args) {
				return "", "", 0, false
			}
			i++
			dataDir = args[i]
		case strings.HasPrefix(arg, "--user-data-dir="):
			dataDir = strings.TrimPrefix(arg, "--user-data-dir=")
		}
	}
	dataDir = filepath.Clean(dataDir)
	idx := strings.Index(dataDir, kokoUserDataMarker)
	if idx < 0 {
		return "", "", 0, false
	}
	rest := dataDir[idx+len(kokoUserDataMarker):]
	node = strings.Split(rest, string(filepath.Separator))[0]
	if node == "" || !strings.HasPrefix(node, "proxy-") {
		return "", "", 0, false
	}
	for _, r := range node[len("proxy-"):] {
		if r < '0' || r > '9' {
			return "", "", 0, false
		}
	}
	return node, dataDir, port, true
}

// ListBrowserTabs lists page tabs for a previously discovered browser.
// System Chrome may use JXA or CDP; Koko always uses CDP on the rediscovered port.
func (d *ChromeDiscovery) ListBrowserTabs(ctx context.Context, browser DiscoveredBrowser) ([]ChromeTab, ChromeListSource, error) {
	if browser.Kind == BrowserKindKoko {
		if browser.Port < 1 {
			return nil, "", ErrChromeCDPUnavailable
		}
		session := chromeSession{id: browser.ID, pid: browser.PID, port: browser.Port, verified: func() bool { return true }}
		id, tabs, err := d.listSession(ctx, session)
		if err != nil {
			return nil, "", err
		}
		if id != "" && id != browser.ID {
			// listSession returns chrome: hash for system sessions; for koko we
			// keep the caller's ID and trust the port probe already done.
		}
		_ = id
		return tabs, ChromeListSourceCDP, nil
	}
	id, tabs, source, err := d.ListWithSource(ctx)
	if err != nil {
		return nil, "", err
	}
	if id != browser.ID {
		return nil, "", fmt.Errorf("Chrome instance changed")
	}
	return tabs, source, nil
}

// ResolveKokoBrowser re-discovers a Koko node by ID and returns a fresh port.
func (d *ChromeDiscovery) ResolveKokoBrowser(ctx context.Context, id string) (DiscoveredBrowser, error) {
	all, err := d.discoverKokoBrowsers(ctx)
	if err != nil {
		return DiscoveredBrowser{}, err
	}
	for _, b := range all {
		if b.ID == id {
			return b, nil
		}
	}
	return DiscoveredBrowser{}, ErrChromeCDPUnavailable
}

// KokoNodeFromID is a best-effort parse of a previously issued koko: id; the
// authoritative node name always comes from DiscoverAll.
func KokoNodeFromName(name string) string {
	const prefix = "Koko KR node "
	if strings.HasPrefix(name, prefix) {
		return strings.TrimSpace(strings.TrimPrefix(name, prefix))
	}
	return ""
}

// Format node for strconv use in tests.
func kokoPortString(port int) string { return strconv.Itoa(port) }
