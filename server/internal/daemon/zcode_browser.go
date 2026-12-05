package daemon

import (
	"context"
	"errors"
	"strings"

	"github.com/multica-ai/multica/server/internal/daemon/localenv"
	"github.com/multica-ai/multica/server/pkg/agent"
)

type chromeDiscovery interface {
	Discover(context.Context) (string, error)
	List(context.Context) (string, []localenv.ChromeTab, error)
}

type chromeMultiDiscovery interface {
	DiscoverAll(context.Context) ([]localenv.DiscoveredBrowser, error)
	ListBrowserTabs(context.Context, localenv.DiscoveredBrowser) ([]localenv.ChromeTab, localenv.ChromeListSource, error)
	ResolveKokoBrowser(context.Context, string) (localenv.DiscoveredBrowser, error)
}

type chromeSourceDiscovery interface {
	ListWithSource(context.Context) (string, []localenv.ChromeTab, localenv.ChromeListSource, error)
}

type zcodeChromeProvider struct {
	discovery chromeDiscovery
	claims    *chromeClaims
}

func newChromeClaims() *chromeClaims {
	return &chromeClaims{
		listed:   make(map[chromeScopeKey]map[string]bool),
		claimed:  make(map[chromeScopeKey]map[string]string),
		sources:  make(map[chromeScopeKey]chromeListSourceKind),
		ports:    make(map[chromeScopeKey]int),
		nodes:    make(map[chromeScopeKey]string),
		elements: make(map[chromeScopeKey]map[string]localenv.CDPElement),
	}
}

func (p *zcodeChromeProvider) ListBrowsers(ctx context.Context, _ agent.ZcodeBrowserScope) ([]agent.ZcodeBrowser, error) {
	if multi, ok := p.discovery.(chromeMultiDiscovery); ok {
		found, err := multi.DiscoverAll(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]agent.ZcodeBrowser, 0, len(found))
		for _, b := range found {
			out = append(out, agent.ZcodeBrowser{ID: b.ID, Name: b.Name})
		}
		return out, nil
	}
	id, err := p.discovery.Discover(ctx)
	if errors.Is(err, localenv.ErrChromeNotRunning) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []agent.ZcodeBrowser{{ID: id, Name: "System Google Chrome"}}, nil
}

func (p *zcodeChromeProvider) ListUserTabs(ctx context.Context, scope agent.ZcodeBrowserScope, browser agent.ZcodeBrowser) ([]agent.ZcodeUserTab, error) {
	id, tabs, source, err := p.listTabs(ctx, browser)
	if err != nil {
		switch {
		case errors.Is(err, localenv.ErrChromeAutomationDenied):
			return nil, agent.ErrBrowserAutomationDenied
		case errors.Is(err, localenv.ErrChromeExited):
			return nil, agent.ErrBrowserExited
		default:
			return nil, err
		}
	}
	if id != browser.ID || browser.Generation != 0 {
		return nil, errors.New("Chrome instance changed")
	}
	if p.claims != nil {
		key, keyErr := chromeScope(scope, browser)
		if keyErr != nil {
			return nil, keyErr
		}
		listed := make(map[string]bool, len(tabs))
		for _, tab := range tabs {
			listed[tab.ID] = true
		}
		p.claims.mu.Lock()
		p.claims.listed[key] = listed
		if source == localenv.ChromeListSourceCDP {
			p.claims.sources[key] = chromeSourceCDP
		} else {
			p.claims.sources[key] = chromeSourceJXA
		}
		if multi, ok := p.discovery.(chromeMultiDiscovery); ok && strings.HasPrefix(browser.ID, "koko:") {
			if fresh, rerr := multi.ResolveKokoBrowser(ctx, browser.ID); rerr == nil {
				p.claims.ports[key] = fresh.Port
				p.claims.nodes[key] = fresh.Node
			}
		} else if multi, ok := p.discovery.(chromeMultiDiscovery); ok {
			if all, aerr := multi.DiscoverAll(ctx); aerr == nil {
				for _, b := range all {
					if b.ID == browser.ID && b.Port > 0 {
						p.claims.ports[key] = b.Port
						break
					}
				}
			}
		}
		p.claims.mu.Unlock()
	}
	result := make([]agent.ZcodeUserTab, 0, len(tabs))
	for _, tab := range tabs {
		title, url := tab.Title, tab.URL
		result = append(result, agent.ZcodeUserTab{ID: tab.ID, Title: &title, URL: &url})
	}
	return result, nil
}

func (p *zcodeChromeProvider) listTabs(ctx context.Context, browser agent.ZcodeBrowser) (string, []localenv.ChromeTab, localenv.ChromeListSource, error) {
	if multi, ok := p.discovery.(chromeMultiDiscovery); ok {
		found, err := multi.DiscoverAll(ctx)
		if err != nil {
			return "", nil, "", err
		}
		var match *localenv.DiscoveredBrowser
		for i := range found {
			if found[i].ID == browser.ID {
				match = &found[i]
				break
			}
		}
		if match == nil {
			return "", nil, "", errors.New("Chrome instance changed")
		}
		tabs, source, err := multi.ListBrowserTabs(ctx, *match)
		return match.ID, tabs, source, err
	}
	if sourced, ok := p.discovery.(chromeSourceDiscovery); ok {
		return sourced.ListWithSource(ctx)
	}
	id, tabs, err := p.discovery.List(ctx)
	return id, tabs, localenv.ChromeListSourceJXA, err
}

// BrowserWritable reports whether DomCUA write commands are available for this browser.
// Koko CDP browsers are always writable; System Chrome is writable only with a live CDP port.
func (p *zcodeChromeProvider) BrowserWritable(ctx context.Context, browser agent.ZcodeBrowser) bool {
	if strings.HasPrefix(browser.ID, "koko:") {
		return true
	}
	multi, ok := p.discovery.(chromeMultiDiscovery)
	if !ok {
		return false
	}
	found, err := multi.DiscoverAll(ctx)
	if err != nil {
		return false
	}
	for _, b := range found {
		if b.ID == browser.ID && b.Source == localenv.ChromeListSourceCDP && b.Port > 0 {
			return true
		}
	}
	return false
}
