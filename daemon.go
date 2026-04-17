package harnessless

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

// ── Daemon ────────────────────────────────────────────────────────────────────

// Daemon maintains a persistent CDP WebSocket connection to Chrome and
// dispatches client requests via a Unix domain socket.
//
// Concurrency model:
//
//	readPump goroutine  ─── reads all Chrome messages, routes to pending channels
//	WorkerCount goroutines ─ drain workerCh; each holds a per-tab RWMutex while
//	                         executing a CDP call, preventing data races across
//	                         concurrent writes or read/write pairs on the same tab
//	handleConn goroutines ─ one per Unix-socket client; serialize per-connection
//	                        sends and push jobs onto workerCh
type Daemon struct {
	// WebSocket to Chrome
	ws   *websocket.Conn
	wsMu sync.Mutex // serialises ws.WriteMessage calls

	// Monotonically increasing CDP message IDs
	msgID atomic.Int64

	// In-flight CDP requests: map[int64]chan *CDPResponse
	pending sync.Map

	// CDP event ring buffer
	eventsMu sync.RWMutex
	events   []Event

	// Tab registry with per-tab RWMutex
	tabMgr *TabManager

	// Default CDP session (attached at startup)
	sessionMu sync.RWMutex
	sessionID string

	// Worker pool: limits concurrent Chrome calls
	workerCh chan workerJob

	ctx    context.Context
	cancel context.CancelFunc

	logger *log.Logger
}

// workerJob bundles a client request with a channel for delivering the response.
type workerJob struct {
	req    ClientRequest
	respCh chan ClientResponse
}

// NewDaemon dials Chrome's CDP WebSocket endpoint and starts the read pump
// and worker-pool goroutines.
func NewDaemon(wsURL string) (*Daemon, error) {
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("dial CDP WebSocket %s: %w", wsURL, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	d := &Daemon{
		ws:       conn,
		events:   make([]Event, 0, MaxEvents),
		tabMgr:   NewTabManager(),
		workerCh: make(chan workerJob, WorkerCount*2),
		ctx:      ctx,
		cancel:   cancel,
		logger:   log.New(os.Stderr, "[daemon] ", log.LstdFlags|log.Lshortfile),
	}

	// Single goroutine owns all Chrome reads ─ no lock needed on reads.
	go d.readPump()

	// Fixed pool of workers serialises Chrome writes to the desired concurrency.
	for i := 0; i < WorkerCount; i++ {
		go d.worker()
	}

	return d, nil
}

// ── Read pump ─────────────────────────────────────────────────────────────────

// readPump is the single goroutine that reads from the Chrome WebSocket.
// It routes replies to pending-request channels and buffers events.
func (d *Daemon) readPump() {
	defer d.cancel() // cancel daemon context if Chrome connection drops
	for {
		_, raw, err := d.ws.ReadMessage()
		if err != nil {
			if d.ctx.Err() == nil {
				d.logger.Printf("WebSocket read error: %v", err)
			}
			return
		}

		var resp CDPResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			d.logger.Printf("unmarshal CDP message: %v", err)
			continue
		}

		if resp.Method != "" && resp.ID == 0 {
			// Unsolicited CDP event
			d.appendEvent(Event{
				Method:    resp.Method,
				Params:    resp.Params,
				SessionID: resp.SessionID,
			})
			continue
		}

		// Reply to a pending request ─ deliver via channel (non-blocking store).
		if ch, ok := d.pending.LoadAndDelete(int64(resp.ID)); ok {
			ch.(chan *CDPResponse) <- &resp
		}
	}
}

func (d *Daemon) appendEvent(e Event) {
	d.eventsMu.Lock()
	defer d.eventsMu.Unlock()
	if len(d.events) >= MaxEvents {
		// Ring-buffer: drop the oldest event.
		copy(d.events, d.events[1:])
		d.events = d.events[:len(d.events)-1]
	}
	d.events = append(d.events, e)
}

// ── CDP I/O ───────────────────────────────────────────────────────────────────

// sendCDP sends a CDP command and waits (up to 30 s) for Chrome's reply.
// It is safe for concurrent use: wsMu guards the write; the read is delivered
// via a dedicated channel by readPump.
func (d *Daemon) sendCDP(method string, params map[string]interface{}, sessionID string) (*CDPResponse, error) {
	id := d.msgID.Add(1)

	req := CDPRequest{
		ID:        int(id),
		Method:    method,
		Params:    params,
		SessionID: sessionID,
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal CDP request: %w", err)
	}

	// Register the reply channel before writing (avoids a race where Chrome
	// replies before we store the channel).
	replyCh := make(chan *CDPResponse, 1)
	d.pending.Store(id, replyCh)

	d.wsMu.Lock()
	err = d.ws.WriteMessage(websocket.TextMessage, data)
	d.wsMu.Unlock()
	if err != nil {
		d.pending.Delete(id)
		return nil, fmt.Errorf("ws write (%s): %w", method, err)
	}

	select {
	case resp := <-replyCh:
		return resp, nil
	case <-time.After(30 * time.Second):
		d.pending.Delete(id)
		return nil, fmt.Errorf("CDP timeout: %s", method)
	case <-d.ctx.Done():
		return nil, fmt.Errorf("daemon shutting down")
	}
}

// ── Session management ────────────────────────────────────────────────────────

func (d *Daemon) getSession() string {
	d.sessionMu.RLock()
	defer d.sessionMu.RUnlock()
	return d.sessionID
}

func (d *Daemon) setSession(s string) {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	d.sessionID = s
}

// attachFirstPage finds the first non-internal page target, attaches to it,
// enables core CDP domains, and registers the session + Tab.
func (d *Daemon) attachFirstPage() error {
	resp, err := d.sendCDP("Target.getTargets", nil, "")
	if err != nil {
		return err
	}
	if resp.Error != nil {
		return fmt.Errorf("Target.getTargets: %s", resp.Error.Message)
	}

	targets, _ := resp.Result["targetInfos"].([]interface{})
	for _, raw := range targets {
		m, _ := raw.(map[string]interface{})
		if typ, _ := m["type"].(string); typ != "page" {
			continue
		}
		url, _ := m["url"].(string)
		if isInternalURL(url) {
			continue
		}
		targetID, _ := m["targetId"].(string)
		title, _ := m["title"].(string)

		ar, err := d.sendCDP("Target.attachToTarget", map[string]interface{}{
			"targetId": targetID,
			"flatten":  true,
		}, "")
		if err != nil {
			return err
		}
		if ar.Error != nil {
			return fmt.Errorf("Target.attachToTarget: %s", ar.Error.Message)
		}

		sid, _ := ar.Result["sessionId"].(string)
		d.setSession(sid)

		// Register tab in manager
		tab := &Tab{TargetID: targetID, URL: url, Title: title, SessionID: sid}
		d.tabMgr.Add(tab)
		d.tabMgr.SetCurrent(targetID)

		// Enable the CDP domains we care about
		for _, domain := range []string{"Page", "DOM", "Runtime", "Network"} {
			//nolint:errcheck
			d.sendCDP(domain+".enable", nil, sid)
		}

		d.logger.Printf("attached to %q (targetID=%s session=%s)", url, targetID, sid)
		return nil
	}
	return fmt.Errorf("no real page target found")
}

// tabForRequest returns the Tab associated with a request's session ID, and
// whether the CDP method is read-only. Returns nil if the tab is not tracked.
func (d *Daemon) tabForRequest(req ClientRequest) (*Tab, bool) {
	sid := req.SessionID
	if sid == "" {
		sid = d.getSession()
	}
	tab := d.tabMgr.BySession(sid)
	return tab, readOnlyMethods[req.Method]
}

// ── Request handling ──────────────────────────────────────────────────────────

// handleRequest processes a single ClientRequest and returns its response.
// It is called exclusively from worker goroutines.
func (d *Daemon) handleRequest(req ClientRequest) ClientResponse {
	if req.Meta != "" {
		return d.handleMeta(req)
	}
	return d.handleCDP(req)
}

func (d *Daemon) handleMeta(req ClientRequest) ClientResponse {
	switch req.Meta {
	case "session":
		return ClientResponse{SessionID: d.getSession()}

	case "set_session":
		d.setSession(req.SessionID)
		return ClientResponse{OK: true}

	case "drain_events":
		d.eventsMu.Lock()
		evs := make([]Event, len(d.events))
		copy(evs, d.events)
		d.events = d.events[:0]
		d.eventsMu.Unlock()
		return ClientResponse{Events: evs}

	case "shutdown":
		defer d.cancel()
		return ClientResponse{OK: true, Shutdown: true}

	default:
		return ClientResponse{Error: "unknown meta command: " + req.Meta}
	}
}

func (d *Daemon) handleCDP(req ClientRequest) ClientResponse {
	// Determine which session to use
	sid := req.SessionID
	if sid == "" && !strings.HasPrefix(req.Method, "Target.") {
		sid = d.getSession()
	}

	// Acquire per-tab lock for the duration of the Chrome round-trip.
	// Read-only methods (screenshot, evaluate, …) take a shared lock so
	// multiple concurrent reads on the same tab can proceed in parallel.
	// Mutating methods take an exclusive write lock.
	if tab, isRead := d.tabForRequest(req); tab != nil {
		if isRead {
			tab.RLock()
			defer tab.RUnlock()
		} else {
			tab.Lock()
			defer tab.Unlock()
		}
	}

	resp, err := d.sendCDP(req.Method, req.Params, sid)
	if err != nil {
		return ClientResponse{Error: err.Error()}
	}
	if resp.Error != nil {
		// Auto-recover stale session: re-attach and retry once.
		if sid != "" && sid == d.getSession() &&
			strings.Contains(resp.Error.Message, "Session with given id not found") {
			d.logger.Printf("stale session %s – re-attaching", sid)
			if raErr := d.attachFirstPage(); raErr != nil {
				return ClientResponse{Error: "session expired; re-attach failed: " + raErr.Error()}
			}
			newSID := d.getSession()
			resp2, err2 := d.sendCDP(req.Method, req.Params, newSID)
			if err2 != nil {
				return ClientResponse{Error: err2.Error()}
			}
			if resp2.Error != nil {
				return ClientResponse{Error: resp2.Error.Message}
			}
			return ClientResponse{Result: resp2.Result}
		}
		return ClientResponse{Error: resp.Error.Message}
	}

	// Keep tab metadata fresh after navigations
	if req.Method == "Page.navigate" {
		if tab := d.tabMgr.BySession(sid); tab != nil {
			if u, ok := req.Params["url"].(string); ok {
				tab.UpdateInfo(u, tab.Title)
			}
		}
	}

	return ClientResponse{Result: resp.Result}
}

// ── Worker pool ───────────────────────────────────────────────────────────────

// worker is one of WorkerCount goroutines that drain the workerCh channel.
// The pool caps concurrency to prevent overwhelming Chrome with parallel calls.
func (d *Daemon) worker() {
	for {
		select {
		case job := <-d.workerCh:
			job.respCh <- d.handleRequest(job.req)
		case <-d.ctx.Done():
			return
		}
	}
}

// ── Unix socket server ────────────────────────────────────────────────────────

// handleConn reads newline-delimited JSON requests from a Unix-socket connection
// and writes corresponding responses back. Each connection is handled in its own
// goroutine; requests within a connection are serialised (one at a time).
func (d *Daemon) handleConn(conn net.Conn) {
	defer conn.Close()
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		var req ClientRequest
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			writeJSON(conn, ClientResponse{Error: "bad request: " + err.Error()})
			continue
		}

		// Submit to worker pool; block until a worker picks it up or daemon stops.
		respCh := make(chan ClientResponse, 1)
		select {
		case d.workerCh <- workerJob{req: req, respCh: respCh}:
		case <-d.ctx.Done():
			return
		}

		resp := <-respCh
		writeJSON(conn, resp)

		if resp.Shutdown {
			return
		}
	}
}

// Serve attaches to the first Chrome page, starts the Unix socket listener,
// and blocks until the daemon context is cancelled.
func (d *Daemon) Serve() error {
	if err := d.attachFirstPage(); err != nil {
		d.logger.Printf("initial attach failed: %v (will retry on first request)", err)
	}

	os.Remove(SockPath) // remove stale socket if any

	ln, err := net.Listen("unix", SockPath)
	if err != nil {
		return fmt.Errorf("listen %s: %w", SockPath, err)
	}
	if err := os.Chmod(SockPath, 0o600); err != nil {
		d.logger.Printf("chmod %s: %v", SockPath, err)
	}

	if err := os.WriteFile(PidPath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600); err != nil {
		d.logger.Printf("write pid: %v", err)
	}

	d.logger.Printf("listening on %s (pid=%d workers=%d)", SockPath, os.Getpid(), WorkerCount)

	// Cleanup goroutine: close listener and remove socket/pid on shutdown.
	go func() {
		<-d.ctx.Done()
		ln.Close()
		d.ws.Close()
		os.Remove(SockPath)
		os.Remove(PidPath)
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if d.ctx.Err() != nil {
				return nil // clean shutdown
			}
			return fmt.Errorf("accept: %w", err)
		}
		go d.handleConn(conn)
	}
}

// ── Entry point ───────────────────────────────────────────────────────────────

// RunDaemon is called by cmd/daemon/main.go. It reads Chrome's WebSocket URL,
// creates a Daemon, wires up OS signal handling, and calls Serve.
func RunDaemon() error {
	// Redirect logs to file (errors also go to stderr).
	if lf, err := os.OpenFile(LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		log.SetOutput(lf)
		defer lf.Close()
	}

	if AlreadyRunning() {
		fmt.Fprintln(os.Stderr, "harnessless daemon is already running")
		return nil
	}

	wsURL, err := GetChromeWSURL()
	if err != nil {
		return fmt.Errorf("locate Chrome: %w", err)
	}
	log.Printf("connecting to Chrome at %s", wsURL)

	d, err := NewDaemon(wsURL)
	if err != nil {
		return fmt.Errorf("init daemon: %w", err)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Println("received shutdown signal")
		d.cancel()
	}()

	return d.Serve()
}

// ── Chrome discovery ──────────────────────────────────────────────────────────

// GetChromeWSURL reads Chrome's DevToolsActivePort file and constructs the
// CDP WebSocket URL. Requires Chrome to be running with remote debugging
// enabled (chrome://inspect/#remote-debugging checkbox).
func GetChromeWSURL() (string, error) {
	dir, err := chromeProfileDir()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(dir, "DevToolsActivePort"))
	if err != nil {
		return "", fmt.Errorf(
			"read DevToolsActivePort (%s): %w\n"+
				"Is Chrome running with remote debugging enabled?\n"+
				"  macOS/Linux: open chrome://inspect/#remote-debugging and tick the checkbox",
			dir, err,
		)
	}
	lines := strings.SplitN(strings.TrimSpace(string(data)), "\n", 2)
	if len(lines) < 2 {
		return "", fmt.Errorf("malformed DevToolsActivePort (got %d lines)", len(lines))
	}
	return fmt.Sprintf("ws://127.0.0.1:%s%s",
		strings.TrimSpace(lines[0]),
		strings.TrimSpace(lines[1]),
	), nil
}

func chromeProfileDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("home dir: %w", err)
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library/Application Support/Google/Chrome"), nil
	case "linux":
		return filepath.Join(home, ".config/google-chrome"), nil
	case "windows":
		return filepath.Join(home, "AppData/Local/Google/Chrome/User Data"), nil
	default:
		return "", fmt.Errorf("unsupported OS %q – set CHROME_PROFILE_DIR env var", runtime.GOOS)
	}
}

// AlreadyRunning returns true if a daemon is already listening on SockPath.
func AlreadyRunning() bool {
	conn, err := net.DialTimeout("unix", SockPath, time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func isInternalURL(u string) bool {
	for _, pfx := range InternalPrefixes {
		if strings.HasPrefix(u, pfx) {
			return true
		}
	}
	return false
}

func writeJSON(conn net.Conn, v interface{}) {
	data, _ := json.Marshal(v)
	conn.Write(append(data, '\n')) //nolint:errcheck
}
