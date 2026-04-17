package harnessless

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"time"
)

// Helpers provides high-level, LLM-friendly browser automation methods.
// Every method is a thin wrapper over Client.CDP, mirroring the Python
// helpers.py design principle: ≤15 lines per function, transparent names,
// easy for a language model to read and edit at runtime.
//
// Create with NewHelpers(client).
type Helpers struct {
	c *Client
}

// NewHelpers wraps client with the high-level browser API.
func NewHelpers(c *Client) *Helpers {
	return &Helpers{c: c}
}

// cdp is a convenience shortcut that uses the daemon's default session.
func (h *Helpers) cdp(method string, params map[string]interface{}) (map[string]interface{}, error) {
	return h.c.CDP(method, "", params)
}

// cdpSID is a convenience shortcut that uses an explicit session ID.
func (h *Helpers) cdpSID(method, sid string, params map[string]interface{}) (map[string]interface{}, error) {
	return h.c.CDP(method, sid, params)
}

// ── Navigation ────────────────────────────────────────────────────────────────

// Goto navigates the active tab to url and waits for the page to finish loading.
func (h *Helpers) Goto(url string) error {
	if _, err := h.cdp("Page.navigate", map[string]interface{}{"url": url}); err != nil {
		return err
	}
	return h.WaitForLoad(15.0)
}

// WaitForLoad polls document.readyState until it is "complete" or timeout
// (in seconds) is exceeded.
func (h *Helpers) WaitForLoad(timeout float64) error {
	deadline := time.Now().Add(time.Duration(timeout * float64(time.Second)))
	for time.Now().Before(deadline) {
		res, err := h.cdp("Runtime.evaluate", map[string]interface{}{
			"expression":    "document.readyState",
			"returnByValue": true,
		})
		if err == nil {
			if result, ok := res["result"].(map[string]interface{}); ok {
				if result["value"] == "complete" {
					return nil
				}
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("page did not reach readyState=complete within %.0fs", timeout)
}

// PageInfo returns the current URL, title, viewport size, scroll position,
// and full document dimensions.
func (h *Helpers) PageInfo() (*PageInfo, error) {
	const expr = `(function(){return{
		url:   location.href,
		title: document.title,
		w:     window.innerWidth,
		h:     window.innerHeight,
		sx:    window.scrollX,
		sy:    window.scrollY,
		pw:    document.documentElement.scrollWidth,
		ph:    document.documentElement.scrollHeight
	}})()`
	res, err := h.cdp("Runtime.evaluate", map[string]interface{}{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  false,
	})
	if err != nil {
		return nil, err
	}
	rv, _ := res["result"].(map[string]interface{})
	val, _ := rv["value"].(map[string]interface{})

	info := &PageInfo{}
	info.URL, _ = val["url"].(string)
	info.Title, _ = val["title"].(string)
	info.W, _ = val["w"].(float64)
	info.H, _ = val["h"].(float64)
	info.SX, _ = val["sx"].(float64)
	info.SY, _ = val["sy"].(float64)
	info.PW, _ = val["pw"].(float64)
	info.PH, _ = val["ph"].(float64)
	return info, nil
}

// ── Mouse input ───────────────────────────────────────────────────────────────

// Click dispatches mousePressed + mouseReleased at (x, y).
// button is "left" (default), "middle", or "right".
// clicks is the clickCount (1 = single, 2 = double); 0 defaults to 1.
func (h *Helpers) Click(x, y float64, button string, clicks int) error {
	if button == "" {
		button = "left"
	}
	if clicks == 0 {
		clicks = 1
	}
	for _, typ := range []string{"mousePressed", "mouseReleased"} {
		_, err := h.cdp("Input.dispatchMouseEvent", map[string]interface{}{
			"type":       typ,
			"x":          x,
			"y":          y,
			"button":     button,
			"clickCount": clicks,
		})
		if err != nil {
			return fmt.Errorf("click (%s): %w", typ, err)
		}
	}
	return nil
}

// Scroll sends a mouseWheel event at (x, y).
// dy < 0 scrolls up; dy > 0 scrolls down.  Zero dy defaults to -300.
// dx controls horizontal scroll.
func (h *Helpers) Scroll(x, y, dy, dx float64) error {
	if dy == 0 && dx == 0 {
		dy = -300
	}
	_, err := h.cdp("Input.dispatchMouseEvent", map[string]interface{}{
		"type":   "mouseWheel",
		"x":      x,
		"y":      y,
		"deltaY": dy,
		"deltaX": dx,
	})
	return err
}

// ── Keyboard input ────────────────────────────────────────────────────────────

// TypeText inserts text directly into the focused element without simulating
// individual key events (faster than PressKey for bulk input).
func (h *Helpers) TypeText(text string) error {
	_, err := h.cdp("Input.insertText", map[string]interface{}{"text": text})
	return err
}

// PressKey dispatches keyDown + keyUp for a named key.
// modifiers is a bitmask: 1=Alt  2=Ctrl  4=Meta/Cmd  8=Shift.
// Common keys: "Enter", "Tab", "Escape", "Backspace", "ArrowDown", etc.
func (h *Helpers) PressKey(key string, modifiers int) error {
	for _, typ := range []string{"keyDown", "keyUp"} {
		_, err := h.cdp("Input.dispatchKeyEvent", map[string]interface{}{
			"type":      typ,
			"key":       key,
			"modifiers": modifiers,
		})
		if err != nil {
			return fmt.Errorf("key %s (%s): %w", key, typ, err)
		}
	}
	return nil
}

// ── Visual ────────────────────────────────────────────────────────────────────

// Screenshot captures the current page as a PNG and writes it to path.
// If path is empty, defaults to /tmp/shot.png.
// Set full=true to capture the entire scrollable document (not just viewport).
func (h *Helpers) Screenshot(path string, full bool) error {
	if path == "" {
		path = "/tmp/shot.png"
	}
	res, err := h.cdp("Page.captureScreenshot", map[string]interface{}{
		"format":                "png",
		"captureBeyondViewport": full,
	})
	if err != nil {
		return err
	}
	dataStr, _ := res["data"].(string)
	decoded, err := base64.StdEncoding.DecodeString(dataStr)
	if err != nil {
		return fmt.Errorf("base64 decode screenshot: %w", err)
	}
	return os.WriteFile(path, decoded, 0o644)
}

// ── JavaScript ────────────────────────────────────────────────────────────────

// JS evaluates a JavaScript expression in the active tab and returns the result.
// If targetID is non-empty, a fresh attachment is made to that target first.
// Async expressions (returning a Promise) are automatically awaited.
func (h *Helpers) JS(expression string, targetID string) (interface{}, error) {
	sid := ""
	if targetID != "" {
		res, err := h.cdpSID("Target.attachToTarget", "", map[string]interface{}{
			"targetId": targetID,
			"flatten":  true,
		})
		if err != nil {
			return nil, fmt.Errorf("attach %s: %w", targetID, err)
		}
		sid, _ = res["sessionId"].(string)
	}
	res, err := h.cdpSID("Runtime.evaluate", sid, map[string]interface{}{
		"expression":    expression,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return nil, err
	}
	rv, _ := res["result"].(map[string]interface{})
	return rv["value"], nil
}

// ── Tab management ────────────────────────────────────────────────────────────

// ListTabs returns all open page targets, optionally including chrome:// pages.
func (h *Helpers) ListTabs(includeChrome bool) ([]Target, error) {
	res, err := h.cdpSID("Target.getTargets", "", nil)
	if err != nil {
		return nil, err
	}
	rawList, _ := res["targetInfos"].([]interface{})
	var tabs []Target
	for _, raw := range rawList {
		m, _ := raw.(map[string]interface{})
		if typ, _ := m["type"].(string); typ != "page" {
			continue
		}
		url, _ := m["url"].(string)
		if !includeChrome && isInternalURL(url) {
			continue
		}
		tabs = append(tabs, Target{
			TargetID: strField(m, "targetId"),
			Type:     strField(m, "type"),
			Title:    strField(m, "title"),
			URL:      url,
		})
	}
	return tabs, nil
}

// CurrentTab returns target info for the tab the daemon is currently attached to.
func (h *Helpers) CurrentTab() (*Target, error) {
	res, err := h.cdp("Target.getTargetInfo", nil)
	if err != nil {
		return nil, err
	}
	ti, _ := res["targetInfo"].(map[string]interface{})
	return &Target{
		TargetID: strField(ti, "targetId"),
		URL:      strField(ti, "url"),
		Title:    strField(ti, "title"),
		Type:     strField(ti, "type"),
	}, nil
}

// SwitchTab attaches the daemon to targetID and updates the default session.
func (h *Helpers) SwitchTab(targetID string) error {
	res, err := h.cdpSID("Target.attachToTarget", "", map[string]interface{}{
		"targetId": targetID,
		"flatten":  true,
	})
	if err != nil {
		return err
	}
	sid, _ := res["sessionId"].(string)
	return h.c.SetSession(sid)
}

// NewTab opens a new browser tab at url and switches to it.
// Pass an empty url to open about:blank.
func (h *Helpers) NewTab(url string) (*Target, error) {
	if url == "" {
		url = "about:blank"
	}
	res, err := h.cdpSID("Target.createTarget", "", map[string]interface{}{"url": url})
	if err != nil {
		return nil, err
	}
	targetID, _ := res["targetId"].(string)
	if err := h.SwitchTab(targetID); err != nil {
		return nil, fmt.Errorf("switch to new tab: %w", err)
	}
	return &Target{TargetID: targetID, URL: url}, nil
}

// EnsureRealTab re-attaches the daemon if the current tab is an internal page
// or the session is stale.
func (h *Helpers) EnsureRealTab() error {
	t, err := h.CurrentTab()
	if err != nil || isInternalURL(t.URL) {
		tabs, listErr := h.ListTabs(false)
		if listErr != nil {
			return listErr
		}
		if len(tabs) == 0 {
			return fmt.Errorf("no real tabs available")
		}
		return h.SwitchTab(tabs[0].TargetID)
	}
	return nil
}

// IframeTarget finds the first iframe-type target whose URL contains substr.
func (h *Helpers) IframeTarget(substr string) (*Target, error) {
	res, err := h.cdpSID("Target.getTargets", "", nil)
	if err != nil {
		return nil, err
	}
	rawList, _ := res["targetInfos"].([]interface{})
	for _, raw := range rawList {
		m, _ := raw.(map[string]interface{})
		url, _ := m["url"].(string)
		if strings.Contains(url, substr) {
			return &Target{
				TargetID: strField(m, "targetId"),
				Type:     strField(m, "type"),
				Title:    strField(m, "title"),
				URL:      url,
			}, nil
		}
	}
	return nil, fmt.Errorf("no iframe target containing %q", substr)
}

// ── Events ────────────────────────────────────────────────────────────────────

// DrainEvents returns all CDP events buffered since the last call and clears
// the buffer.  Thin alias over Client.DrainEvents for convenience.
func (h *Helpers) DrainEvents() ([]Event, error) {
	return h.c.DrainEvents()
}

// ── Utilities ─────────────────────────────────────────────────────────────────

// Wait pauses execution for seconds.
func (h *Helpers) Wait(seconds float64) {
	time.Sleep(time.Duration(seconds * float64(time.Second)))
}

// Client returns the underlying Client for raw CDP access.
func (h *Helpers) Client() *Client { return h.c }

// ── internal ──────────────────────────────────────────────────────────────────

func strField(m map[string]interface{}, key string) string {
	s, _ := m[key].(string)
	return s
}
