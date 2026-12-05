package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"

	"github.com/multica-ai/multica/server/internal/daemon/localenv"
	"github.com/multica-ai/multica/server/pkg/agent"
)

type chromeListSourceKind int

const (
	chromeSourceJXA chromeListSourceKind = iota
	chromeSourceCDP
)

type chromeJXAPageDiscovery interface {
	ClaimJXATab(context.Context, string, string) (localenv.ChromeJXAClaim, error)
	SnapshotJXATab(context.Context, string, string) (localenv.ChromeJXASnapshot, error)
}

type chromeCDPPageDiscovery interface {
	CDPClaimTab(context.Context, int, string) (localenv.ChromeJXAClaim, error)
	CDPSnapshotTab(context.Context, int, string) (localenv.CDPSnapshot, error)
	CDPNavigate(context.Context, int, string, string) error
	CDPClickRef(context.Context, int, string, string, bool) error
	CDPClickAt(context.Context, int, string, float64, float64, bool) error
	CDPType(context.Context, int, string, string) error
	CDPKeypress(context.Context, int, string, []string) error
	CDPScrollBy(context.Context, int, string, string, float64, float64) error
}

type chromeScopeKey struct {
	session, workspaceKey, workspacePath, workspaceIdentity, remoteSession, clientMode, sessionContext string
	browserID                                                                                          string
	generation                                                                                         int64
}

type chromeClaims struct {
	mu       sync.Mutex
	listed   map[chromeScopeKey]map[string]bool
	claimed  map[chromeScopeKey]map[string]string // handle -> original tab id
	sources  map[chromeScopeKey]chromeListSourceKind
	ports    map[chromeScopeKey]int
	nodes    map[chromeScopeKey]string
	elements map[chromeScopeKey]map[string]localenv.CDPElement
}

func chromeScope(scope agent.ZcodeBrowserScope, browser agent.ZcodeBrowser) (chromeScopeKey, error) {
	if scope.SessionID == "" || scope.WorkspaceKey == "" || scope.WorkspacePath == "" || scope.ClientMode == "" || scope.SessionContext != "live" || browser.ID == "" {
		return chromeScopeKey{}, errors.New("invalid browser scope")
	}
	return chromeScopeKey{scope.SessionID, scope.WorkspaceKey, scope.WorkspacePath, scope.WorkspaceIdentity, scope.RemoteSessionID, scope.ClientMode, scope.SessionContext, browser.ID, browser.Generation}, nil
}

func (p *zcodeChromeProvider) ClaimTab(ctx context.Context, scope agent.ZcodeBrowserScope, browser agent.ZcodeBrowser, userTabID string) (agent.ZcodeBrowserTab, error) {
	key, err := chromeScope(scope, browser)
	if err != nil || p.claims == nil {
		return agent.ZcodeBrowserTab{}, errors.New("invalid browser scope")
	}
	p.claims.mu.Lock()
	defer p.claims.mu.Unlock()
	if !p.claims.listed[key][userTabID] {
		return agent.ZcodeBrowserTab{}, errors.New("tab not listed for scope")
	}
	var result localenv.ChromeJXAClaim
	if p.claims.sources[key] == chromeSourceCDP {
		cdp, ok := p.discovery.(chromeCDPPageDiscovery)
		if !ok {
			return agent.ZcodeBrowserTab{}, errors.New("claim unsupported")
		}
		port, perr := p.resolveCDPPortLocked(ctx, key, browser)
		if perr != nil {
			return agent.ZcodeBrowserTab{}, chromeProviderError(perr)
		}
		result, err = cdp.CDPClaimTab(ctx, port, userTabID)
	} else {
		jxa, ok := p.discovery.(chromeJXAPageDiscovery)
		if !ok {
			return agent.ZcodeBrowserTab{}, errors.New("claim unsupported")
		}
		result, err = jxa.ClaimJXATab(ctx, browser.ID, userTabID)
	}
	if err != nil {
		return agent.ZcodeBrowserTab{}, chromeProviderError(err)
	}
	if err := ctx.Err(); err != nil {
		return agent.ZcodeBrowserTab{}, err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return agent.ZcodeBrowserTab{}, err
	}
	handle := "claimed:" + hex.EncodeToString(random[:])
	if p.claims.claimed[key] == nil {
		p.claims.claimed[key] = map[string]string{}
	}
	p.claims.claimed[key][handle] = userTabID
	active := true
	return agent.ZcodeBrowserTab{TabID: handle, URL: result.URL, Title: result.Title, Viewport: agent.ZcodeBrowserViewport{Width: result.Viewport.Width, Height: result.Viewport.Height}, Active: &active}, nil
}

func (p *zcodeChromeProvider) Snapshot(ctx context.Context, scope agent.ZcodeBrowserScope, browser agent.ZcodeBrowser, tabID string, _ agent.ZcodeBrowserSnapshotOptions) (agent.ZcodeBrowserSnapshot, error) {
	key, err := chromeScope(scope, browser)
	if err != nil || p.claims == nil {
		return agent.ZcodeBrowserSnapshot{}, errors.New("invalid browser scope")
	}
	p.claims.mu.Lock()
	defer p.claims.mu.Unlock()
	original, ok := p.claims.claimed[key][tabID]
	if !ok {
		return agent.ZcodeBrowserSnapshot{}, errors.New("tab not claimed for scope")
	}
	if p.claims.sources[key] == chromeSourceCDP {
		cdp, ok := p.discovery.(chromeCDPPageDiscovery)
		if !ok {
			return agent.ZcodeBrowserSnapshot{}, errors.New("snapshot unsupported")
		}
		port, perr := p.resolveCDPPortLocked(ctx, key, browser)
		if perr != nil {
			return agent.ZcodeBrowserSnapshot{}, chromeProviderError(perr)
		}
		snap, err := cdp.CDPSnapshotTab(ctx, port, original)
		if err != nil {
			return agent.ZcodeBrowserSnapshot{}, chromeProviderError(err)
		}
		if err := ctx.Err(); err != nil {
			return agent.ZcodeBrowserSnapshot{}, err
		}
		dom := make([]agent.ZcodeBrowserDOMNode, 0, len(snap.DOM))
		for _, n := range snap.DOM {
			node := agent.ZcodeBrowserDOMNode{Tag: n.Tag, Depth: n.Depth, InViewport: n.InViewport}
			if n.Text != "" {
				text := n.Text
				node.Text = &text
			}
			dom = append(dom, node)
		}
		els := make([]agent.ZcodeBrowserSnapshotElement, 0, len(snap.Elements))
		if p.claims.elements[key] == nil {
			p.claims.elements[key] = map[string]localenv.CDPElement{}
		}
		for _, e := range snap.Elements {
			p.claims.elements[key][tabID+"|"+e.Ref] = e
			var role, name, text *string
			if e.Role != "" {
				r := e.Role
				role = &r
			}
			if e.Name != "" {
				n := e.Name
				name = &n
			}
			if e.Text != "" {
				t := e.Text
				text = &t
			}
			els = append(els, agent.ZcodeBrowserSnapshotElement{
				Ref: e.Ref, Tag: e.Tag, Role: role, Name: name, Text: text, Selector: e.Selector, XPath: e.XPath,
				Rect: agent.ZcodeBrowserRect{X: e.X, Y: e.Y, Width: e.Width, Height: e.Height}, InViewport: e.InViewport,
			})
		}
		return agent.ZcodeBrowserSnapshot{URL: snap.URL, Title: snap.Title, DOM: &dom, DOMTruncated: &snap.DOMTruncated, Elements: els, Truncated: snap.DOMTruncated}, nil
	}
	jxa, ok := p.discovery.(chromeJXAPageDiscovery)
	if !ok {
		return agent.ZcodeBrowserSnapshot{}, errors.New("snapshot unsupported")
	}
	result, err := jxa.SnapshotJXATab(ctx, browser.ID, original)
	if err != nil {
		return agent.ZcodeBrowserSnapshot{}, chromeProviderError(err)
	}
	if err := ctx.Err(); err != nil {
		return agent.ZcodeBrowserSnapshot{}, err
	}
	dom := make([]agent.ZcodeBrowserDOMNode, 0, len(result.DOM))
	for _, n := range result.DOM {
		node := agent.ZcodeBrowserDOMNode{Tag: n.Tag, Depth: n.Depth, InViewport: n.InViewport}
		if n.Text != "" {
			text := n.Text
			node.Text = &text
		}
		dom = append(dom, node)
	}
	return agent.ZcodeBrowserSnapshot{URL: result.URL, Title: result.Title, DOM: &dom, DOMTruncated: &result.DOMTruncated, Elements: []agent.ZcodeBrowserSnapshotElement{}, Truncated: result.Truncated}, nil
}

func (p *zcodeChromeProvider) resolveCDPPortLocked(ctx context.Context, key chromeScopeKey, browser agent.ZcodeBrowser) (int, error) {
	multi, ok := p.discovery.(chromeMultiDiscovery)
	if !ok {
		if port := p.claims.ports[key]; port > 0 {
			return port, nil
		}
		return 0, localenv.ErrChromeCDPUnavailable
	}
	if strings.HasPrefix(browser.ID, "koko:") {
		fresh, err := multi.ResolveKokoBrowser(ctx, browser.ID)
		if err != nil {
			return 0, err
		}
		p.claims.ports[key] = fresh.Port
		p.claims.nodes[key] = fresh.Node
		return fresh.Port, nil
	}
	all, err := multi.DiscoverAll(ctx)
	if err != nil {
		return 0, err
	}
	for _, b := range all {
		if b.ID == browser.ID && b.Port > 0 {
			p.claims.ports[key] = b.Port
			return b.Port, nil
		}
	}
	if port := p.claims.ports[key]; port > 0 {
		return port, nil
	}
	return 0, localenv.ErrChromeCDPUnavailable
}

func (p *zcodeChromeProvider) Navigate(ctx context.Context, scope agent.ZcodeBrowserScope, browser agent.ZcodeBrowser, tabID, url string) error {
	return p.withCDPTab(ctx, scope, browser, tabID, func(d chromeCDPPageDiscovery, port int, original string) error {
		return d.CDPNavigate(ctx, port, original, url)
	})
}

func (p *zcodeChromeProvider) Click(ctx context.Context, scope agent.ZcodeBrowserScope, browser agent.ZcodeBrowser, tabID, ref string, x, y *float64, double bool) error {
	return p.withCDPTab(ctx, scope, browser, tabID, func(d chromeCDPPageDiscovery, port int, original string) error {
		if ref != "" {
			return d.CDPClickRef(ctx, port, original, ref, double)
		}
		if x != nil && y != nil {
			return d.CDPClickAt(ctx, port, original, *x, *y, double)
		}
		return errors.New("click requires ref or coordinates")
	})
}

// LastDownloadLanding surfaces the CDP Downloads bridge result after a
// download-like DomCUA click / downloadMedia.
func (p *zcodeChromeProvider) LastDownloadLanding() *agent.ZcodeBrowserDownloadLanding {
	l := localenv.LastDownloadLanding()
	if l == nil || l.Path == "" {
		return nil
	}
	return &agent.ZcodeBrowserDownloadLanding{
		Path:              l.Path,
		Bytes:             l.Bytes,
		SHA256:            l.SHA256,
		SuggestedFilename: l.SuggestedFilename,
		URL:               l.URL,
		GUID:              l.GUID,
		State:             l.State,
		CompletedAt:       l.CompletedAt,
	}
}

func (p *zcodeChromeProvider) TypeText(ctx context.Context, scope agent.ZcodeBrowserScope, browser agent.ZcodeBrowser, tabID, text string) error {
	return p.withCDPTab(ctx, scope, browser, tabID, func(d chromeCDPPageDiscovery, port int, original string) error {
		return d.CDPType(ctx, port, original, text)
	})
}

func (p *zcodeChromeProvider) Keypress(ctx context.Context, scope agent.ZcodeBrowserScope, browser agent.ZcodeBrowser, tabID string, keys []string) error {
	return p.withCDPTab(ctx, scope, browser, tabID, func(d chromeCDPPageDiscovery, port int, original string) error {
		return d.CDPKeypress(ctx, port, original, keys)
	})
}

func (p *zcodeChromeProvider) Scroll(ctx context.Context, scope agent.ZcodeBrowserScope, browser agent.ZcodeBrowser, tabID, ref string, scrollX, scrollY float64) error {
	return p.withCDPTab(ctx, scope, browser, tabID, func(d chromeCDPPageDiscovery, port int, original string) error {
		return d.CDPScrollBy(ctx, port, original, ref, scrollX, scrollY)
	})
}

func (p *zcodeChromeProvider) withCDPTab(ctx context.Context, scope agent.ZcodeBrowserScope, browser agent.ZcodeBrowser, tabID string, fn func(chromeCDPPageDiscovery, int, string) error) error {
	key, err := chromeScope(scope, browser)
	if err != nil || p.claims == nil {
		return errors.New("invalid browser scope")
	}
	cdp, ok := p.discovery.(chromeCDPPageDiscovery)
	if !ok {
		return errors.New("write unsupported")
	}
	p.claims.mu.Lock()
	defer p.claims.mu.Unlock()
	original, ok := p.claims.claimed[key][tabID]
	if !ok {
		return errors.New("tab not claimed for scope")
	}
	if p.claims.sources[key] != chromeSourceCDP {
		return errors.New("write requires CDP browser")
	}
	port, err := p.resolveCDPPortLocked(ctx, key, browser)
	if err != nil {
		return chromeProviderError(err)
	}
	return chromeProviderError(fn(cdp, port, original))
}

func chromeProviderError(err error) error {
	switch {
	case errors.Is(err, localenv.ErrChromeAutomationDenied):
		return agent.ErrBrowserAutomationDenied
	case errors.Is(err, localenv.ErrChromeExited):
		return agent.ErrBrowserExited
	default:
		return err
	}
}
