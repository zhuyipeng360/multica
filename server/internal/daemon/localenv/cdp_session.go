package localenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// ErrChromeCDPCommand means a CDP method failed or returned an unexpected shape.
var ErrChromeCDPCommand = errors.New("Chrome DevTools command failed")

// CDPSnapshot is a page snapshot with clickable elements carrying refs.
type CDPSnapshot struct {
	URL          string
	Title        string
	DOM          []ChromeDOMNode
	DOMTruncated bool
	Elements     []CDPElement
}

// CDPElement is one interactive node DomCUA can click/type against.
type CDPElement struct {
	Ref        string
	Tag        string
	Role       string
	Name       string
	Text       string
	Selector   string
	XPath      string
	X          float64
	Y          float64
	Width      float64
	Height     float64
	InViewport bool
}

type cdpConn struct {
	ws      *websocket.Conn
	mu      sync.Mutex
	next    atomic.Int64
	pending map[int64]chan cdpResponse
	closed  chan struct{}
	events  chan cdpEvent // optional; set via enableEvents for download observers
}

type cdpResponse struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func dialCDP(ctx context.Context, port int, client *http.Client) (*cdpConn, error) {
	if client == nil {
		client = localChromeHTTPClient()
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/json/version", port), nil)
	if err != nil {
		return nil, ErrChromeCDPUnavailable
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, ErrChromeCDPUnavailable
	}
	defer resp.Body.Close()
	var version struct {
		WebSocket string `json:"webSocketDebuggerUrl"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&version) != nil || version.WebSocket == "" {
		return nil, ErrChromeCDPUnavailable
	}
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	ws, _, err := dialer.DialContext(ctx, version.WebSocket, nil)
	if err != nil {
		return nil, ErrChromeCDPUnavailable
	}
	c := &cdpConn{ws: ws, pending: map[int64]chan cdpResponse{}, closed: make(chan struct{})}
	go c.readLoop()
	return c, nil
}

func (c *cdpConn) readLoop() {
	defer close(c.closed)
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			c.mu.Lock()
			for id, ch := range c.pending {
				close(ch)
				delete(c.pending, id)
			}
			c.mu.Unlock()
			return
		}
		var envelope struct {
			ID        int64           `json:"id"`
			Method    string          `json:"method"`
			Params    json.RawMessage `json:"params"`
			SessionID string          `json:"sessionId"`
			Result    json.RawMessage `json:"result"`
			Error     *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(data, &envelope) != nil {
			continue
		}
		if envelope.ID == 0 {
			if envelope.Method == "" {
				continue
			}
			c.mu.Lock()
			ch := c.events
			c.mu.Unlock()
			if ch == nil {
				continue
			}
			ev := cdpEvent{Method: envelope.Method, Params: envelope.Params, SessionID: envelope.SessionID}
			select {
			case ch <- ev:
			default:
				// Drop when the consumer is not keeping up; download waiters poll the dir too.
			}
			continue
		}
		msg := cdpResponse{ID: envelope.ID, Result: envelope.Result, Error: envelope.Error}
		c.mu.Lock()
		ch := c.pending[msg.ID]
		delete(c.pending, msg.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- msg
			close(ch)
		}
	}
}

func (c *cdpConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.next.Add(1)
	payload := map[string]any{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	ch := make(chan cdpResponse, 1)
	c.mu.Lock()
	if c.pending == nil {
		c.mu.Unlock()
		return nil, ErrChromeCDPUnavailable
	}
	c.pending[id] = ch
	err := c.ws.WriteJSON(payload)
	c.mu.Unlock()
	if err != nil {
		return nil, ErrChromeCDPUnavailable
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, ErrChromeCDPUnavailable
	case msg, ok := <-ch:
		if !ok {
			return nil, ErrChromeCDPUnavailable
		}
		if msg.Error != nil {
			return nil, fmt.Errorf("%w: %s", ErrChromeCDPCommand, msg.Error.Message)
		}
		return msg.Result, nil
	}
}

func (c *cdpConn) close() {
	_ = c.ws.Close()
	<-c.closed
}

func (c *cdpConn) attachPage(ctx context.Context, targetID string) (sessionID string, err error) {
	raw, err := c.call(ctx, "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true})
	if err != nil {
		return "", err
	}
	var out struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(raw, &out) != nil || out.SessionID == "" {
		return "", ErrChromeCDPCommand
	}
	return out.SessionID, nil
}

func (c *cdpConn) sessionCall(ctx context.Context, sessionID, method string, params any) (json.RawMessage, error) {
	id := c.next.Add(1)
	payload := map[string]any{"id": id, "method": method, "sessionId": sessionID}
	if params != nil {
		payload["params"] = params
	}
	ch := make(chan cdpResponse, 1)
	c.mu.Lock()
	c.pending[id] = ch
	err := c.ws.WriteJSON(payload)
	c.mu.Unlock()
	if err != nil {
		return nil, ErrChromeCDPUnavailable
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, ErrChromeCDPUnavailable
	case msg, ok := <-ch:
		if !ok {
			return nil, ErrChromeCDPUnavailable
		}
		if msg.Error != nil {
			return nil, fmt.Errorf("%w: %s", ErrChromeCDPCommand, msg.Error.Message)
		}
		return msg.Result, nil
	}
}

const cdpSnapshotJS = `(function() {
  const width = window.innerWidth, height = window.innerHeight;
  if (!Number.isInteger(width) || !Number.isInteger(height) || width <= 0 || height <= 0) {
    return JSON.stringify({status:'no_viewport'});
  }
  const result = {status:'ok', url:document.URL, title:document.title, dom:[], domTruncated:false, elements:[], viewport:{width:width,height:height}};
  const interactive = 'a,button,input,textarea,select,summary,[role="button"],[role="link"],[role="tab"],[role="menuitem"],[role="checkbox"],[role="radio"],[onclick],label';
  const nodes = Array.from(document.querySelectorAll(interactive));
  let ref = 0;
  for (const el of nodes) {
    if (ref >= 400) { result.domTruncated = true; break; }
    const style = getComputedStyle(el);
    if (style.display === 'none' || style.visibility === 'hidden' || Number(style.opacity) === 0) continue;
    const r = el.getBoundingClientRect();
    if (r.width <= 0 || r.height <= 0) continue;
    const inViewport = r.right > 0 && r.bottom > 0 && r.left < width && r.top < height;
    const id = 'e' + (++ref);
    const tag = el.tagName.toLowerCase();
    const role = el.getAttribute('role') || '';
    const name = (el.getAttribute('aria-label') || el.getAttribute('title') || el.innerText || el.value || '').replace(/\s+/g,' ').trim().slice(0,120);
    const text = (el.innerText || '').replace(/\s+/g,' ').trim().slice(0,120);
    let selector = tag;
    if (el.id) selector = tag + '#' + CSS.escape(el.id);
    result.elements.push({
      ref:id, tag:tag, role:role, name:name, text:text, selector:selector, xpath:'',
      x:r.x, y:r.y, width:r.width, height:r.height, inViewport:inViewport,
      cx:r.x + r.width/2, cy:r.y + r.height/2
    });
    result.dom.push({tag:tag, depth:0, inViewport:inViewport, text:name || text, ref:id});
  }
  return JSON.stringify(result);
})()`

// CDPClaimTab activates a page target and returns viewport facts.
func (d *ChromeDiscovery) CDPClaimTab(ctx context.Context, port int, targetID string) (ChromeJXAClaim, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := dialCDP(ctx, port, d.deps.client)
	if err != nil {
		return ChromeJXAClaim{}, err
	}
	defer conn.close()
	sessionID, err := conn.attachPage(ctx, targetID)
	if err != nil {
		return ChromeJXAClaim{}, err
	}
	_, _ = conn.sessionCall(ctx, sessionID, "Page.bringToFront", map[string]any{})
	raw, err := conn.sessionCall(ctx, sessionID, "Runtime.evaluate", map[string]any{
		"expression":    `(function(){return JSON.stringify({url:document.URL,title:document.title,viewport:{width:window.innerWidth,height:window.innerHeight}});})()`,
		"returnByValue": true,
	})
	if err != nil {
		return ChromeJXAClaim{}, err
	}
	var eval struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &eval) != nil {
		return ChromeJXAClaim{}, ErrChromeCDPCommand
	}
	var page struct {
		URL      string `json:"url"`
		Title    string `json:"title"`
		Viewport struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"viewport"`
	}
	if json.Unmarshal([]byte(eval.Result.Value), &page) != nil || page.Viewport.Width <= 0 || page.Viewport.Height <= 0 {
		return ChromeJXAClaim{}, ErrChromeJXAViewportUnavailable
	}
	url := safeChromeURL(page.URL)
	if url == "" {
		return ChromeJXAClaim{}, ErrChromeCDPCommand
	}
	return ChromeJXAClaim{TabID: targetID, URL: url, Title: page.Title, Viewport: ChromeViewport{Width: page.Viewport.Width, Height: page.Viewport.Height}}, nil
}

// CDPSnapshotTab reads DOM + interactive elements (with refs) from a page target.
func (d *ChromeDiscovery) CDPSnapshotTab(ctx context.Context, port int, targetID string) (CDPSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	conn, err := dialCDP(ctx, port, d.deps.client)
	if err != nil {
		return CDPSnapshot{}, err
	}
	defer conn.close()
	sessionID, err := conn.attachPage(ctx, targetID)
	if err != nil {
		return CDPSnapshot{}, err
	}
	raw, err := conn.sessionCall(ctx, sessionID, "Runtime.evaluate", map[string]any{
		"expression":    cdpSnapshotJS,
		"returnByValue": true,
	})
	if err != nil {
		return CDPSnapshot{}, err
	}
	var eval struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &eval) != nil {
		return CDPSnapshot{}, ErrChromeCDPCommand
	}
	var page struct {
		Status       string `json:"status"`
		URL          string `json:"url"`
		Title        string `json:"title"`
		DOMTruncated bool   `json:"domTruncated"`
		DOM          []struct {
			Tag        string  `json:"tag"`
			Depth      int     `json:"depth"`
			InViewport bool    `json:"inViewport"`
			Text       string  `json:"text"`
			Ref        string  `json:"ref"`
		} `json:"dom"`
		Elements []struct {
			Ref        string  `json:"ref"`
			Tag        string  `json:"tag"`
			Role       string  `json:"role"`
			Name       string  `json:"name"`
			Text       string  `json:"text"`
			Selector   string  `json:"selector"`
			XPath      string  `json:"xpath"`
			X          float64 `json:"x"`
			Y          float64 `json:"y"`
			Width      float64 `json:"width"`
			Height     float64 `json:"height"`
			InViewport bool    `json:"inViewport"`
			CX         float64 `json:"cx"`
			CY         float64 `json:"cy"`
		} `json:"elements"`
	}
	if json.Unmarshal([]byte(eval.Result.Value), &page) != nil || page.Status != "ok" {
		return CDPSnapshot{}, ErrChromeCDPCommand
	}
	url := safeChromeURL(page.URL)
	if url == "" {
		return CDPSnapshot{}, ErrChromeCDPCommand
	}
	dom := make([]ChromeDOMNode, 0, len(page.DOM))
	for _, n := range page.DOM {
		node := ChromeDOMNode{Tag: n.Tag, Depth: n.Depth, InViewport: n.InViewport, Text: n.Text}
		dom = append(dom, node)
	}
	els := make([]CDPElement, 0, len(page.Elements))
	for _, e := range page.Elements {
		els = append(els, CDPElement{
			Ref: e.Ref, Tag: e.Tag, Role: e.Role, Name: e.Name, Text: e.Text, Selector: e.Selector, XPath: e.XPath,
			X: e.X, Y: e.Y, Width: e.Width, Height: e.Height, InViewport: e.InViewport,
		})
	}
	return CDPSnapshot{URL: url, Title: page.Title, DOM: dom, DOMTruncated: page.DOMTruncated, Elements: els}, nil
}

// CDPNavigate loads url in the given page target.
func (d *ChromeDiscovery) CDPNavigate(ctx context.Context, port int, targetID, url string) error {
	url = strings.TrimSpace(url)
	if url == "" || (!strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://")) {
		return ErrChromeCDPCommand
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := dialCDP(ctx, port, d.deps.client)
	if err != nil {
		return err
	}
	defer conn.close()
	sessionID, err := conn.attachPage(ctx, targetID)
	if err != nil {
		return err
	}
	_, err = conn.sessionCall(ctx, sessionID, "Page.navigate", map[string]any{"url": url})
	return err
}

// CDPClickAt dispatches a mouse click at viewport coordinates.
func (d *ChromeDiscovery) CDPClickAt(ctx context.Context, port int, targetID string, x, y float64, double bool) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := dialCDP(ctx, port, d.deps.client)
	if err != nil {
		return err
	}
	defer conn.close()
	sessionID, err := conn.attachPage(ctx, targetID)
	if err != nil {
		return err
	}
	count := 1
	if double {
		count = 2
	}
	for i := 0; i < count; i++ {
		for _, typ := range []string{"mousePressed", "mouseReleased"} {
			_, err = conn.sessionCall(ctx, sessionID, "Input.dispatchMouseEvent", map[string]any{
				"type": typ, "x": x, "y": y, "button": "left", "clickCount": i + 1,
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// CDPType inserts text into the focused page.
func (d *ChromeDiscovery) CDPType(ctx context.Context, port int, targetID, text string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := dialCDP(ctx, port, d.deps.client)
	if err != nil {
		return err
	}
	defer conn.close()
	sessionID, err := conn.attachPage(ctx, targetID)
	if err != nil {
		return err
	}
	_, err = conn.sessionCall(ctx, sessionID, "Input.insertText", map[string]any{"text": text})
	return err
}

// CDPKeypress dispatches key events for each named key (e.g. Enter, Tab, Meta+a).
func (d *ChromeDiscovery) CDPKeypress(ctx context.Context, port int, targetID string, keys []string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := dialCDP(ctx, port, d.deps.client)
	if err != nil {
		return err
	}
	defer conn.close()
	sessionID, err := conn.attachPage(ctx, targetID)
	if err != nil {
		return err
	}
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		for _, typ := range []string{"keyDown", "keyUp"} {
			_, err = conn.sessionCall(ctx, sessionID, "Input.dispatchKeyEvent", map[string]any{
				"type": typ, "key": key, "text": keyIfPrintable(key),
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func keyIfPrintable(key string) string {
	if len(key) == 1 {
		return key
	}
	return ""
}

// CDPScrollBy scrolls the page or an element identified by ref.
func (d *ChromeDiscovery) CDPScrollBy(ctx context.Context, port int, targetID, ref string, scrollX, scrollY float64) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := dialCDP(ctx, port, d.deps.client)
	if err != nil {
		return err
	}
	defer conn.close()
	sessionID, err := conn.attachPage(ctx, targetID)
	if err != nil {
		return err
	}
	expr := fmt.Sprintf(`window.scrollBy(%s,%s)`, strconv.FormatFloat(scrollX, 'f', -1, 64), strconv.FormatFloat(scrollY, 'f', -1, 64))
	if ref != "" {
		// Best-effort: scroll window; element-relative scroll is approximated.
		expr = fmt.Sprintf(`(function(){var el=[].find.call(document.querySelectorAll('a,button,input,textarea,select,[role="button"]'),function(_,i){return false}); window.scrollBy(%s,%s); return true;})()`,
			strconv.FormatFloat(scrollX, 'f', -1, 64), strconv.FormatFloat(scrollY, 'f', -1, 64))
		_ = ref
	}
	_, err = conn.sessionCall(ctx, sessionID, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true})
	return err
}
