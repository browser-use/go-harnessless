// Package harnessless is a daemon-based Chrome DevTools Protocol bridge.
// It mirrors the Python harnessless design but adds Go-native concurrency:
// goroutines for I/O, sync.RWMutex for per-tab locking, a channel-based
// worker pool to cap Chrome concurrency, and channel-delivered CDP responses.
package harnessless

// ── CDP wire types ────────────────────────────────────────────────────────────

// CDPRequest is a message sent to Chrome over the CDP WebSocket.
type CDPRequest struct {
	ID        int                    `json:"id"`
	Method    string                 `json:"method"`
	Params    map[string]interface{} `json:"params,omitempty"`
	SessionID string                 `json:"sessionId,omitempty"`
}

// CDPResponse is a message received from Chrome over the CDP WebSocket.
// It is either a reply to a CDPRequest (ID set) or an unsolicited event
// (Method set, ID == 0).
type CDPResponse struct {
	ID        int                    `json:"id,omitempty"`
	Method    string                 `json:"method,omitempty"` // set for events
	Result    map[string]interface{} `json:"result,omitempty"`
	Error     *CDPError              `json:"error,omitempty"`
	Params    map[string]interface{} `json:"params,omitempty"` // set for events
	SessionID string                 `json:"sessionId,omitempty"`
}

// CDPError is the error payload returned by Chrome for failed CDP commands.
type CDPError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ── Unix-socket protocol types ────────────────────────────────────────────────

// ClientRequest is sent by a client to the daemon over the Unix socket.
// Either Method (CDP passthrough) or Meta (daemon control) must be set.
type ClientRequest struct {
	// CDP passthrough fields
	Method    string                 `json:"method,omitempty"`
	Params    map[string]interface{} `json:"params,omitempty"`
	SessionID string                 `json:"session_id,omitempty"`

	// Daemon meta-command: "session", "set_session", "drain_events", "shutdown"
	Meta string `json:"meta,omitempty"`
}

// ClientResponse is sent from the daemon to a client over the Unix socket.
type ClientResponse struct {
	Result    interface{} `json:"result,omitempty"`
	Error     string      `json:"error,omitempty"`
	Events    []Event     `json:"events,omitempty"`
	SessionID string      `json:"session_id,omitempty"`
	OK        bool        `json:"ok,omitempty"`
	Shutdown  bool        `json:"_shutdown,omitempty"`
}

// Event is a CDP event captured by the daemon and buffered for clients.
type Event struct {
	Method    string                 `json:"method"`
	Params    map[string]interface{} `json:"params"`
	SessionID string                 `json:"session_id"`
}

// ── Browser model types ───────────────────────────────────────────────────────

// Target represents a Chrome DevTools Protocol target (page, iframe, worker…).
type Target struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	URL      string `json:"url"`
}

// PageInfo holds viewport, scroll, and document dimensions for the current page.
type PageInfo struct {
	URL   string  `json:"url"`
	Title string  `json:"title"`
	W     float64 `json:"w"`  // window.innerWidth
	H     float64 `json:"h"`  // window.innerHeight
	SX    float64 `json:"sx"` // window.scrollX
	SY    float64 `json:"sy"` // window.scrollY
	PW    float64 `json:"pw"` // document.documentElement.scrollWidth
	PH    float64 `json:"ph"` // document.documentElement.scrollHeight
}

// ── Constants ─────────────────────────────────────────────────────────────────

const (
	// SockPath is the Unix domain socket the daemon listens on.
	SockPath = "/tmp/harnessless.sock"
	// PidPath is where the daemon writes its process ID.
	PidPath = "/tmp/harnessless.pid"
	// LogPath is the daemon's log file.
	LogPath = "/tmp/harnessless.log"
	// MaxEvents is the maximum number of CDP events held in the ring buffer.
	MaxEvents = 500
	// WorkerCount is the size of the CDP worker pool (limits Chrome concurrency).
	WorkerCount = 4
)

// InternalPrefixes lists URL prefixes that identify browser-internal pages.
// These are excluded from normal tab enumeration.
var InternalPrefixes = []string{
	"chrome://",
	"chrome-untrusted://",
	"devtools://",
	"chrome-extension://",
	"about:",
}

// readOnlyMethods is the set of CDP methods that only query state and therefore
// acquire a tab read-lock rather than a write-lock.
var readOnlyMethods = map[string]bool{
	"Page.captureScreenshot": true,
	"Page.printToPDF":        true,
	"Runtime.evaluate":       true,
	"Target.getTargets":      true,
	"Target.getTargetInfo":   true,
	"DOM.getDocument":        true,
	"DOM.querySelector":      true,
	"DOM.querySelectorAll":   true,
}
