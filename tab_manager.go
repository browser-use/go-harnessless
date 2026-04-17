package harnessless

import "sync"

// Tab represents a live browser tab with its own read/write mutex.
//
// The RWMutex enables fine-grained concurrency:
//   - Multiple goroutines may hold a read-lock simultaneously (e.g., two
//     concurrent screenshot+page_info calls on the same tab).
//   - Mutating operations (navigate, click, type) hold a write-lock, blocking
//     all other access to this tab until the mutation completes.
//
// This is per-tab, not global: operations on different tabs proceed in
// parallel regardless of what any single tab is doing.
type Tab struct {
	TargetID  string
	URL       string
	Title     string
	SessionID string

	mu sync.RWMutex // guards the fields above
}

// RLock acquires the tab's shared read lock.
func (t *Tab) RLock() { t.mu.RLock() }

// RUnlock releases the tab's shared read lock.
func (t *Tab) RUnlock() { t.mu.RUnlock() }

// Lock acquires the tab's exclusive write lock.
func (t *Tab) Lock() { t.mu.Lock() }

// Unlock releases the tab's exclusive write lock.
func (t *Tab) Unlock() { t.mu.Unlock() }

// UpdateInfo updates the tab's mutable metadata under the write lock.
func (t *Tab) UpdateInfo(url, title string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.URL = url
	t.Title = title
}

// Snapshot returns a copy of the tab's metadata under the read lock.
func (t *Tab) Snapshot() (targetID, url, title, sessionID string) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.TargetID, t.URL, t.Title, t.SessionID
}

// ── TabManager ────────────────────────────────────────────────────────────────

// TabManager maintains the registry of known tabs and the currently-active tab.
//
// The manager-level RWMutex guards the map and the current-target pointer.
// Per-Tab mutexes guard the Tab's own fields (URL, Title, SessionID).
//
// Concurrency guarantee: reading the map (Get, List, Current) is lock-free for
// readers; structural mutations (Add, Remove, SetCurrent) briefly write-lock.
type TabManager struct {
	mu      sync.RWMutex
	tabs    map[string]*Tab // key: TargetID
	current string          // TargetID of the active tab
}

// NewTabManager allocates an empty TabManager.
func NewTabManager() *TabManager {
	return &TabManager{tabs: make(map[string]*Tab)}
}

// Add registers a tab. If a tab with the same TargetID already exists it is
// replaced.
func (tm *TabManager) Add(tab *Tab) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.tabs[tab.TargetID] = tab
}

// Get retrieves a tab by its TargetID.  Returns (nil, false) if not found.
func (tm *TabManager) Get(targetID string) (*Tab, bool) {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	t, ok := tm.tabs[targetID]
	return t, ok
}

// BySession finds the tab whose SessionID matches sid.
// Returns nil if no matching tab exists.
func (tm *TabManager) BySession(sid string) *Tab {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	for _, t := range tm.tabs {
		if t.SessionID == sid {
			return t
		}
	}
	return nil
}

// List returns a snapshot of all registered tabs.  The returned slice is a
// copy; callers should not mutate it.
func (tm *TabManager) List() []*Tab {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	out := make([]*Tab, 0, len(tm.tabs))
	for _, t := range tm.tabs {
		out = append(out, t)
	}
	return out
}

// SetCurrent marks the tab with the given TargetID as active.
func (tm *TabManager) SetCurrent(targetID string) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.current = targetID
}

// Current returns the TargetID of the active tab, or "" if none is set.
func (tm *TabManager) Current() string {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return tm.current
}

// CurrentTab returns the active Tab, or nil if none is set.
func (tm *TabManager) CurrentTab() *Tab {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	if tm.current == "" {
		return nil
	}
	return tm.tabs[tm.current]
}

// Remove deregisters a tab. If the tab was current, current is cleared.
func (tm *TabManager) Remove(targetID string) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	delete(tm.tabs, targetID)
	if tm.current == targetID {
		tm.current = ""
	}
}
