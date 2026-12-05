//go:build livekoko

package localenv

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestLiveDiscoverAll(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	all, err := NewChromeDiscovery().DiscoverAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	type row struct {
		ID, Name, Kind, Node, Source string
		Port, PID                    int
	}
	out := make([]row, 0, len(all))
	for _, b := range all {
		out = append(out, row{b.ID, b.Name, string(b.Kind), b.Node, string(b.Source), b.Port, b.PID})
	}
	_ = enc.Encode(out)
	var hasKoko, hasSystem bool
	for _, b := range all {
		if b.Kind == BrowserKindKoko && b.Node != "" && b.Port > 0 {
			hasKoko = true
		}
		if b.Kind == BrowserKindSystem {
			hasSystem = true
		}
	}
	if !hasKoko {
		t.Fatal("expected Koko browser")
	}
	t.Logf("system=%v koko=%v count=%d", hasSystem, hasKoko, len(all))
}
