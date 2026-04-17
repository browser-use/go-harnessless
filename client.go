package harnessless

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"time"
)

// Client is a thin connector to the harnessless daemon's Unix socket.
//
// Typical usage:
//
//	c := harnessless.NewClient()
//	if err := c.EnsureDaemon(0); err != nil { log.Fatal(err) }
//	h := harnessless.NewHelpers(c)
//	h.Goto("https://example.com")
//
// Each Send call opens a fresh connection so multiple goroutines may safely
// share a single Client (each call is independently serialised through its
// own connection).
type Client struct {
	sockPath string
}

// NewClient returns a Client pointed at the default socket path.
func NewClient() *Client {
	return &Client{sockPath: SockPath}
}

// NewClientAt returns a Client pointed at a custom socket path (useful for
// tests or running multiple daemons on the same machine).
func NewClientAt(sockPath string) *Client {
	return &Client{sockPath: sockPath}
}

// ── Low-level transport ───────────────────────────────────────────────────────

// Send delivers req to the daemon and returns the response.
// It opens a new connection for each call: this is intentionally stateless so
// that the caller does not need to manage connection lifetimes.
func (c *Client) Send(req ClientRequest) (ClientResponse, error) {
	conn, err := net.DialTimeout("unix", c.sockPath, 3*time.Second)
	if err != nil {
		return ClientResponse{}, fmt.Errorf("connect daemon (%s): %w", c.sockPath, err)
	}
	defer conn.Close()

	// Total round-trip deadline: CDP timeout (30 s) + a small buffer.
	conn.SetDeadline(time.Now().Add(35 * time.Second)) //nolint:errcheck

	data, err := json.Marshal(req)
	if err != nil {
		return ClientResponse{}, fmt.Errorf("marshal request: %w", err)
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		return ClientResponse{}, fmt.Errorf("send request: %w", err)
	}

	scanner := bufio.NewScanner(conn)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return ClientResponse{}, fmt.Errorf("read response: %w", err)
		}
		return ClientResponse{}, fmt.Errorf("daemon closed connection without responding")
	}

	var resp ClientResponse
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		return ClientResponse{}, fmt.Errorf("unmarshal response: %w", err)
	}
	return resp, nil
}

// ── CDP passthrough ───────────────────────────────────────────────────────────

// CDP sends a raw CDP command through the daemon and returns the result map.
// Pass an empty sessionID to use the daemon's current default session.
func (c *Client) CDP(method string, sessionID string, params map[string]interface{}) (map[string]interface{}, error) {
	resp, err := c.Send(ClientRequest{Method: method, Params: params, SessionID: sessionID})
	if err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("%s: %s", method, resp.Error)
	}
	result, _ := resp.Result.(map[string]interface{})
	return result, nil
}

// ── Session management ────────────────────────────────────────────────────────

// GetSession returns the daemon's current default CDP session ID.
func (c *Client) GetSession() (string, error) {
	resp, err := c.Send(ClientRequest{Meta: "session"})
	if err != nil {
		return "", err
	}
	return resp.SessionID, nil
}

// SetSession overwrites the daemon's default session ID.
// Use after SwitchTab or NewTab to make sure subsequent calls target the
// newly-active tab.
func (c *Client) SetSession(sessionID string) error {
	resp, err := c.Send(ClientRequest{Meta: "set_session", SessionID: sessionID})
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("set_session: daemon returned not-ok")
	}
	return nil
}

// ── Event buffer ──────────────────────────────────────────────────────────────

// DrainEvents atomically retrieves all buffered CDP events and clears the
// daemon's event queue.  Returns an empty (non-nil) slice if there are none.
func (c *Client) DrainEvents() ([]Event, error) {
	resp, err := c.Send(ClientRequest{Meta: "drain_events"})
	if err != nil {
		return nil, err
	}
	if resp.Events == nil {
		return []Event{}, nil
	}
	return resp.Events, nil
}

// ── Daemon lifecycle ──────────────────────────────────────────────────────────

// DaemonAlive returns true if the daemon accepts a connection within 1 second.
func (c *Client) DaemonAlive() bool {
	conn, err := net.DialTimeout("unix", c.sockPath, time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// EnsureDaemon starts the daemon if it is not already running.
// It waits up to waitSecs for the daemon to become ready; 0 uses the default
// of 8 seconds.  EnsureDaemon is idempotent and safe to call on every script
// invocation.
//
// The daemon binary is assumed to be the same executable as the caller with
// the sub-command "daemon" (see cmd/daemon/main.go). Override by setting the
// HARNESSLESS_DAEMON env var to a custom path.
func (c *Client) EnsureDaemon(waitSecs float64) error {
	if c.DaemonAlive() {
		return nil
	}
	if waitSecs <= 0 {
		waitSecs = 8
	}

	daemonBin := os.Getenv("HARNESSLESS_DAEMON")
	if daemonBin == "" {
		// Default: look for a "harnessless-daemon" binary on PATH.
		var err error
		daemonBin, err = exec.LookPath("harnessless-daemon")
		if err != nil {
			return fmt.Errorf(
				"daemon not running and harnessless-daemon binary not found on PATH\n"+
					"  build it with: go build -o harnessless-daemon ./cmd/daemon\n"+
					"  or set HARNESSLESS_DAEMON=/path/to/binary",
			)
		}
	}

	cmd := exec.Command(daemonBin)
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start daemon %s: %w", daemonBin, err)
	}

	deadline := time.Now().Add(time.Duration(waitSecs * float64(time.Second)))
	for time.Now().Before(deadline) {
		if c.DaemonAlive() {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("daemon did not become ready within %.0f seconds", waitSecs)
}

// Shutdown requests the daemon to exit gracefully.
func (c *Client) Shutdown() error {
	_, err := c.Send(ClientRequest{Meta: "shutdown"})
	return err
}
