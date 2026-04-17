// Command harnessless-client is a command-line interface for the harnessless
// daemon. It provides one subcommand per browser action so shell scripts and
// LLM tool-calls can drive Chrome without writing Go code.
//
// Usage:
//
//	harnessless-client <command> [args...]
//
// Commands:
//
//	goto   <url>              Navigate the active tab
//	click  <x> <y>            Left-click at (x, y)
//	dclick <x> <y>            Double-click at (x, y)
//	rclick <x> <y>            Right-click at (x, y)
//	type   <text>             Insert text into focused element
//	key    <key> [modifiers]  Press a named key (Enter, Tab, Escape, …)
//	scroll <x> <y> [dy] [dx] Scroll at (x, y); dy negative = up
//	shot   [path] [full]      Screenshot → path (default /tmp/shot.png)
//	info                      Print URL, title, viewport, scroll as JSON
//	js     <expr>             Evaluate JavaScript, print result
//	tabs                      List open tabs as JSON
//	tab    <targetId>         Switch to a tab by target ID
//	newtab [url]              Open a new tab (default about:blank)
//	events                    Drain and print buffered CDP events
//	cdp    <method> [json]    Raw CDP passthrough
//	alive                     Exit 0 if daemon is alive, 1 otherwise
//	shutdown                  Ask the daemon to exit
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"

	harnessless "github.com/browser-use/go-harnessless"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(1)
	}

	c := harnessless.NewClient()
	h := harnessless.NewHelpers(c)
	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	// ── Navigation ──────────────────────────────────────────────────────────
	case "goto":
		need(cmd, args, 1)
		die(h.Goto(args[0]))

	// ── Mouse ────────────────────────────────────────────────────────────────
	case "click":
		need(cmd, args, 2)
		x, y := mustFloat(args[0]), mustFloat(args[1])
		die(h.Click(x, y, "left", 1))

	case "dclick":
		need(cmd, args, 2)
		x, y := mustFloat(args[0]), mustFloat(args[1])
		die(h.Click(x, y, "left", 2))

	case "rclick":
		need(cmd, args, 2)
		x, y := mustFloat(args[0]), mustFloat(args[1])
		die(h.Click(x, y, "right", 1))

	case "scroll":
		need(cmd, args, 2)
		x, y := mustFloat(args[0]), mustFloat(args[1])
		dy, dx := -300.0, 0.0
		if len(args) >= 3 {
			dy = mustFloat(args[2])
		}
		if len(args) >= 4 {
			dx = mustFloat(args[3])
		}
		die(h.Scroll(x, y, dy, dx))

	// ── Keyboard ─────────────────────────────────────────────────────────────
	case "type":
		need(cmd, args, 1)
		die(h.TypeText(args[0]))

	case "key":
		need(cmd, args, 1)
		mods := 0
		if len(args) >= 2 {
			mods = int(mustFloat(args[1]))
		}
		die(h.PressKey(args[0], mods))

	// ── Visual ───────────────────────────────────────────────────────────────
	case "shot":
		path := ""
		full := false
		if len(args) >= 1 {
			path = args[0]
		}
		if len(args) >= 2 {
			full = (args[1] == "true" || args[1] == "1")
		}
		die(h.Screenshot(path, full))
		if path == "" {
			path = "/tmp/shot.png"
		}
		fmt.Println(path)

	// ── Page info ────────────────────────────────────────────────────────────
	case "info":
		info, err := h.PageInfo()
		die(err)
		printJSON(info)

	// ── JavaScript ───────────────────────────────────────────────────────────
	case "js":
		need(cmd, args, 1)
		val, err := h.JS(args[0], "")
		die(err)
		printJSON(val)

	// ── Tab management ───────────────────────────────────────────────────────
	case "tabs":
		tabs, err := h.ListTabs(false)
		die(err)
		printJSON(tabs)

	case "tab":
		need(cmd, args, 1)
		die(h.SwitchTab(args[0]))

	case "newtab":
		url := ""
		if len(args) >= 1 {
			url = args[0]
		}
		t, err := h.NewTab(url)
		die(err)
		printJSON(t)

	// ── Events ───────────────────────────────────────────────────────────────
	case "events":
		evs, err := h.DrainEvents()
		die(err)
		printJSON(evs)

	// ── Raw CDP ──────────────────────────────────────────────────────────────
	case "cdp":
		need(cmd, args, 1)
		var params map[string]interface{}
		if len(args) >= 2 {
			if err := json.Unmarshal([]byte(args[1]), &params); err != nil {
				log.Fatalf("invalid JSON params: %v", err)
			}
		}
		result, err := c.CDP(args[0], "", params)
		die(err)
		printJSON(result)

	// ── Daemon control ───────────────────────────────────────────────────────
	case "alive":
		if c.DaemonAlive() {
			fmt.Println("alive")
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "daemon not running")
		os.Exit(1)

	case "shutdown":
		die(c.Shutdown())

	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s\n", cmd, usage)
		os.Exit(1)
	}
}

// ── helpers ───────────────────────────────────────────────────────────────────

func die(err error) {
	if err != nil {
		log.Fatalf("error: %v", err)
	}
}

func need(cmd string, args []string, n int) {
	if len(args) < n {
		log.Fatalf("%s requires %d argument(s), got %d", cmd, n, len(args))
	}
}

func mustFloat(s string) float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		log.Fatalf("expected a number, got %q: %v", s, err)
	}
	return v
}

func printJSON(v interface{}) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		log.Fatalf("encode JSON: %v", err)
	}
}

const usage = `harnessless-client — CLI for the harnessless Chrome automation daemon

USAGE:
  harnessless-client <command> [args...]

NAVIGATION:
  goto   <url>                Navigate the active tab to url
  info                        Print URL, title, viewport, scroll as JSON

MOUSE:
  click  <x> <y>              Left-click at (x, y)
  dclick <x> <y>              Double-click at (x, y)
  rclick <x> <y>              Right-click at (x, y)
  scroll <x> <y> [dy] [dx]   Scroll at (x, y); dy<0 = up (default -300)

KEYBOARD:
  type   <text>               Insert text into focused element
  key    <key> [modifiers]    Press key (1=Alt 2=Ctrl 4=Meta 8=Shift)

VISUAL:
  shot   [path] [full]        PNG screenshot → path (default /tmp/shot.png)

JAVASCRIPT:
  js     <expr>               Evaluate JS expression, print result as JSON

TABS:
  tabs                        List open tabs as JSON array
  tab    <targetId>           Switch to tab by target ID
  newtab [url]                Open new tab (default about:blank)

EVENTS:
  events                      Drain and print buffered CDP events

RAW CDP:
  cdp    <Method> [json]      Pass-through CDP call, print result as JSON

DAEMON:
  alive                       Exit 0 if daemon running, 1 otherwise
  shutdown                    Ask daemon to exit gracefully`
