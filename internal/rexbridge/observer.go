package rexbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	rexassets "rex-bots/assets/rex"
)

// ObserverSchemaVersion is the expected NDJSON schema version emitted by observer.lua.
const ObserverSchemaVersion = 1

const (
	defaultInitialBackoff = 250 * time.Millisecond
	defaultMaxBackoff     = 10 * time.Second
	maxObserverLineBytes  = 1 << 20 // 1 MiB
)

// SessionInfo mirrors a Rex session entry from session.list / observer events.
type SessionInfo struct {
	SessionID string `json:"session_id"`
	Label     string `json:"label"`
}

// BlockInfo mirrors a Rex block entry from session.list_blocks.
type BlockInfo struct {
	BlockID     string `json:"block_id"`
	Label       string `json:"label"`
	CreatorName string `json:"creator_name"`
	Flavor      string `json:"flavor"`
	Placement   string `json:"placement"`
	WindowID    string `json:"window_id,omitempty"`
	LayerID     string `json:"layer_id,omitempty"`
	Owner       string `json:"owner,omitempty"`
}

// ProgramStatusOwner identifies the process that emitted an OSC 7501 record.
type ProgramStatusOwner struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
}

// ProgramStatusRecord mirrors a Rex OSC 7501 record returned by program_status
// or terminal.program_status_changed.
type ProgramStatusRecord struct {
	ID           string              `json:"id,omitempty"`
	State        string              `json:"state"`
	Kind         string              `json:"kind,omitempty"`
	App          string              `json:"app,omitempty"`
	EffectiveApp string              `json:"effective_app,omitempty"`
	Title        string              `json:"title,omitempty"`
	Msg          string              `json:"msg,omitempty"`
	Progress     *int                `json:"progress,omitempty"`
	Owner        *ProgramStatusOwner `json:"owner,omitempty"`
	UpdatedAt    string              `json:"updated_at,omitempty"`
}

// ClientDetails mirrors client.list[].info.
type ClientDetails struct {
	Kind     string `json:"kind,omitempty"`
	Label    string `json:"label,omitempty"`
	Name     string `json:"name,omitempty"`
	Platform string `json:"platform,omitempty"`
	Version  string `json:"version,omitempty"`
}

// ClientPrincipal mirrors client.list[].principal.
type ClientPrincipal struct {
	Kind      string `json:"kind,omitempty"`
	Transport string `json:"transport,omitempty"`
	Display   string `json:"display,omitempty"`
	Node      string `json:"node,omitempty"`
	LoginName string `json:"login_name,omitempty"`
}

// LuaArray decodes JSON arrays normally and also tolerates an empty JSON object
// `{}` emitted by Rex's Lua rex.json.encode({}) for empty tables. Any non-empty
// JSON object fails closed with a decode error so schema bugs are never masked.
type LuaArray[T any] []T

// UnmarshalJSON implements json.Unmarshaler with empty-object `{}` tolerance.
func (a *LuaArray[T]) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*a = nil
		return nil
	}
	if trimmed[0] == '{' {
		if len(trimmed) >= 2 && trimmed[len(trimmed)-1] == '}' && len(bytes.TrimSpace(trimmed[1:len(trimmed)-1])) == 0 {
			*a = make([]T, 0)
			return nil
		}
		return fmt.Errorf("rexbridge: cannot unmarshal non-empty object into slice %T", []T(nil))
	}
	var out []T
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return err
	}
	*a = out
	return nil
}

// ClientInfo mirrors a connected Rex client (local Mac app or Remote Mac/iOS client).
type ClientInfo struct {
	ClientID         string          `json:"client_id"`
	Info             ClientDetails   `json:"info,omitempty"`
	Principal        ClientPrincipal `json:"principal,omitempty"`
	ConnectedAt      string          `json:"connected_at,omitempty"`
	ConnectionState  string          `json:"connection_state,omitempty"`
	ConnectionLostAt string          `json:"connection_lost_at,omitempty"`
	SessionIDs       []string        `json:"session_ids,omitempty"`
}

// UnmarshalJSON tolerates Lua empty-table `{}` encoding for session_ids.
func (c *ClientInfo) UnmarshalJSON(data []byte) error {
	type wireClient struct {
		ClientID         string           `json:"client_id"`
		Info             ClientDetails    `json:"info,omitempty"`
		Principal        ClientPrincipal  `json:"principal,omitempty"`
		ConnectedAt      string           `json:"connected_at,omitempty"`
		ConnectionState  string           `json:"connection_state,omitempty"`
		ConnectionLostAt string           `json:"connection_lost_at,omitempty"`
		SessionIDs       LuaArray[string] `json:"session_ids,omitempty"`
	}
	var w wireClient
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*c = ClientInfo{
		ClientID:         w.ClientID,
		Info:             w.Info,
		Principal:        w.Principal,
		ConnectedAt:      w.ConnectedAt,
		ConnectionState:  w.ConnectionState,
		ConnectionLostAt: w.ConnectionLostAt,
		SessionIDs:       []string(w.SessionIDs),
	}
	return nil
}

// IsConnectedApp reports whether c is a live interactive Rex app client
// (local or Rex Remote over Tailscale/pairing).
func (c ClientInfo) IsConnectedApp() bool {
	if c.ClientID == "" {
		return false
	}
	if strings.EqualFold(c.ConnectionState, "lost") {
		return false
	}
	return strings.EqualFold(c.Info.Kind, "app")
}

// ObserverEvent represents one versioned NDJSON event emitted by observer.lua.
type ObserverEvent struct {
	V              int                              `json:"v"`
	Event          string                           `json:"event"`
	TS             int64                            `json:"ts,omitempty"`
	SessionID      string                           `json:"session_id,omitempty"`
	BlockID        string                           `json:"block_id,omitempty"`
	WindowID       string                           `json:"window_id,omitempty"`
	ClientID       string                           `json:"client_id,omitempty"`
	Label          string                           `json:"label,omitempty"`
	ID             string                           `json:"id,omitempty"`
	IDs            []string                         `json:"ids,omitempty"`
	Reason         string                           `json:"reason,omitempty"`
	Record         *ProgramStatusRecord             `json:"record,omitempty"`
	Revision       *int64                           `json:"revision,omitempty"`
	Added          []BlockInfo                      `json:"added,omitempty"`
	Removed        []string                         `json:"removed,omitempty"`
	Detached       []string                         `json:"detached,omitempty"`
	PlacedBlockIDs []string                         `json:"placed_block_ids,omitempty"`
	Client         *ClientInfo                      `json:"client,omitempty"`
	Sessions       []SessionInfo                    `json:"sessions,omitempty"`
	Blocks         map[string][]BlockInfo           `json:"blocks,omitempty"`
	SessionBlocks  []BlockInfo                      `json:"-"` // populated for session_created
	Statuses       map[string][]ProgramStatusRecord `json:"statuses,omitempty"`
	Clients        []ClientInfo                     `json:"clients,omitempty"`
	Op             string                           `json:"op,omitempty"`
	Error          string                           `json:"error,omitempty"`
}

// ParseObserverLine parses and validates a single NDJSON line from observer.lua.
// All array fields accept both JSON arrays `[...]` and Lua empty tables `{}`
// via LuaArray[T], while rejecting non-empty objects fail-closed.
func ParseObserverLine(line []byte) (ObserverEvent, error) {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" {
		return ObserverEvent{}, errors.New("rexbridge: empty observer line")
	}

	var wire struct {
		V              int                                        `json:"v"`
		Event          string                                     `json:"event"`
		TS             int64                                      `json:"ts,omitempty"`
		SessionID      string                                     `json:"session_id,omitempty"`
		BlockID        string                                     `json:"block_id,omitempty"`
		WindowID       string                                     `json:"window_id,omitempty"`
		ClientID       string                                     `json:"client_id,omitempty"`
		Label          string                                     `json:"label,omitempty"`
		ID             string                                     `json:"id,omitempty"`
		IDs            LuaArray[string]                           `json:"ids,omitempty"`
		Reason         string                                     `json:"reason,omitempty"`
		Record         *ProgramStatusRecord                       `json:"record,omitempty"`
		Revision       *int64                                     `json:"revision,omitempty"`
		Added          LuaArray[BlockInfo]                        `json:"added,omitempty"`
		Removed        LuaArray[string]                           `json:"removed,omitempty"`
		Detached       LuaArray[string]                           `json:"detached,omitempty"`
		PlacedBlockIDs LuaArray[string]                           `json:"placed_block_ids,omitempty"`
		Client         *ClientInfo                                `json:"client,omitempty"`
		Sessions       LuaArray[SessionInfo]                      `json:"sessions,omitempty"`
		RawBlocks      json.RawMessage                            `json:"blocks,omitempty"`
		Statuses       map[string]LuaArray[ProgramStatusRecord]   `json:"statuses,omitempty"`
		Clients        LuaArray[ClientInfo]                       `json:"clients,omitempty"`
		Op             string                                     `json:"op,omitempty"`
		Error          string                                     `json:"error,omitempty"`
	}
	if err := json.Unmarshal([]byte(trimmed), &wire); err != nil {
		return ObserverEvent{}, fmt.Errorf("rexbridge: decode observer event: %w", err)
	}
	if wire.V != ObserverSchemaVersion {
		return ObserverEvent{}, fmt.Errorf("rexbridge: unsupported observer schema version %d (want %d)", wire.V, ObserverSchemaVersion)
	}
	if strings.TrimSpace(wire.Event) == "" {
		return ObserverEvent{}, errors.New("rexbridge: observer event missing event field")
	}

	ev := ObserverEvent{
		V:              wire.V,
		Event:          wire.Event,
		TS:             wire.TS,
		SessionID:      wire.SessionID,
		BlockID:        wire.BlockID,
		WindowID:       wire.WindowID,
		ClientID:       wire.ClientID,
		Label:          wire.Label,
		ID:             wire.ID,
		IDs:            []string(wire.IDs),
		Reason:         wire.Reason,
		Record:         wire.Record,
		Revision:       wire.Revision,
		Added:          []BlockInfo(wire.Added),
		Removed:        []string(wire.Removed),
		Detached:       []string(wire.Detached),
		PlacedBlockIDs: []string(wire.PlacedBlockIDs),
		Client:         wire.Client,
		Sessions:       []SessionInfo(wire.Sessions),
		Clients:        []ClientInfo(wire.Clients),
		Op:             wire.Op,
		Error:          wire.Error,
	}

	if wire.Statuses != nil {
		ev.Statuses = make(map[string][]ProgramStatusRecord, len(wire.Statuses))
		for bid, recs := range wire.Statuses {
			ev.Statuses[bid] = []ProgramStatusRecord(recs)
		}
	}

	rawBlocks := bytes.TrimSpace(wire.RawBlocks)
	if len(rawBlocks) > 0 && !bytes.Equal(rawBlocks, []byte("null")) {
		// Dispatch explicitly by event name so `"blocks":{}` on `session_created`
		// (emitted by Lua rex.json.encode({}) for an empty session) is decoded as
		// an empty SessionBlocks slice rather than misclassified as a snapshot map.
		switch ev.Event {
		case "snapshot":
			var bySession map[string]LuaArray[BlockInfo]
			if err := json.Unmarshal(rawBlocks, &bySession); err != nil {
				return ObserverEvent{}, fmt.Errorf("rexbridge: decode snapshot blocks map: %w", err)
			}
			ev.Blocks = make(map[string][]BlockInfo, len(bySession))
			for sid, blist := range bySession {
				ev.Blocks[sid] = []BlockInfo(blist)
			}
		case "session_created":
			var list LuaArray[BlockInfo]
			if err := json.Unmarshal(rawBlocks, &list); err != nil {
				return ObserverEvent{}, fmt.Errorf("rexbridge: decode session blocks list: %w", err)
			}
			ev.SessionBlocks = []BlockInfo(list)
		default:
			switch rawBlocks[0] {
			case '{':
				var bySession map[string]LuaArray[BlockInfo]
				if err := json.Unmarshal(rawBlocks, &bySession); err != nil {
					return ObserverEvent{}, fmt.Errorf("rexbridge: decode blocks map: %w", err)
				}
				ev.Blocks = make(map[string][]BlockInfo, len(bySession))
				for sid, blist := range bySession {
					ev.Blocks[sid] = []BlockInfo(blist)
				}
			case '[':
				var list LuaArray[BlockInfo]
				if err := json.Unmarshal(rawBlocks, &list); err != nil {
					return ObserverEvent{}, fmt.Errorf("rexbridge: decode blocks list: %w", err)
				}
				ev.SessionBlocks = []BlockInfo(list)
			}
		}
	}
	return ev, nil
}

// ClientActivitySnapshot summarizes connected interactive clients and recent
// interaction timestamps for Rex Remote-aware IM mute decisions.
type ClientActivitySnapshot struct {
	ConnectedAppCount int
	ActiveAppCount    int
	ConnectedApps     []ClientInfo
	LastActivityAt    time.Time
	AnyActive         bool
}

// StateTracker maintains an in-memory synchronized view of Rex sessions,
// placed/detached blocks, OSC 7501 program statuses, and interactive client
// activity across local and Rex Remote clients.
type StateTracker struct {
	mu               sync.RWMutex
	sessions         map[string]SessionInfo
	blocks           map[string]map[string]BlockInfo // session_id -> block_id -> BlockInfo
	lastRevision     map[string]int64
	statuses         map[string]map[string]ProgramStatusRecord // block_id -> record_id -> record
	clients          map[string]ClientInfo
	clientLastActive map[string]time.Time
	lastActivityAt   time.Time
}

// NewStateTracker creates an empty StateTracker.
func NewStateTracker() *StateTracker {
	return &StateTracker{
		sessions:         make(map[string]SessionInfo),
		blocks:           make(map[string]map[string]BlockInfo),
		lastRevision:     make(map[string]int64),
		statuses:         make(map[string]map[string]ProgramStatusRecord),
		clients:          make(map[string]ClientInfo),
		clientLastActive: make(map[string]time.Time),
	}
}

// Apply updates the tracker state from one ObserverEvent at timestamp at.
func (t *StateTracker) Apply(ev ObserverEvent, at time.Time) {
	if at.IsZero() {
		at = time.Now().UTC()
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	switch ev.Event {
	case "snapshot":
		t.sessions = make(map[string]SessionInfo, len(ev.Sessions))
		for _, s := range ev.Sessions {
			if s.SessionID != "" {
				t.sessions[s.SessionID] = s
			}
		}
		t.blocks = make(map[string]map[string]BlockInfo, len(ev.Blocks))
		t.lastRevision = make(map[string]int64)
		for sid, blist := range ev.Blocks {
			bm := make(map[string]BlockInfo, len(blist))
			for _, b := range blist {
				if b.BlockID != "" {
					bm[b.BlockID] = b
				}
			}
			t.blocks[sid] = bm
		}
		t.statuses = make(map[string]map[string]ProgramStatusRecord, len(ev.Statuses))
		for bid, recs := range ev.Statuses {
			rm := make(map[string]ProgramStatusRecord, len(recs))
			for _, r := range recs {
				rm[r.ID] = r
			}
			t.statuses[bid] = rm
		}
		t.clients = make(map[string]ClientInfo, len(ev.Clients))
		t.clientLastActive = make(map[string]time.Time, len(ev.Clients))
		for _, c := range ev.Clients {
			if c.ClientID == "" {
				continue
			}
			t.clients[c.ClientID] = c
			if c.IsConnectedApp() {
				t.clientLastActive[c.ClientID] = at
				if at.After(t.lastActivityAt) {
					t.lastActivityAt = at
				}
			}
		}

	case "session_created":
		if ev.SessionID == "" {
			return
		}
		t.sessions[ev.SessionID] = SessionInfo{SessionID: ev.SessionID, Label: ev.Label}
		bm := make(map[string]BlockInfo, len(ev.SessionBlocks))
		for _, b := range ev.SessionBlocks {
			if b.BlockID != "" {
				bm[b.BlockID] = b
			}
		}
		t.blocks[ev.SessionID] = bm

	case "session_destroyed":
		if ev.SessionID == "" {
			return
		}
		for bid := range t.blocks[ev.SessionID] {
			delete(t.statuses, bid)
		}
		delete(t.sessions, ev.SessionID)
		delete(t.blocks, ev.SessionID)
		delete(t.lastRevision, ev.SessionID)

	case "session_reconciled":
		if ev.SessionID == "" {
			return
		}
		if ev.Revision != nil {
			if prev, ok := t.lastRevision[ev.SessionID]; ok && *ev.Revision <= prev {
				return
			}
			t.lastRevision[ev.SessionID] = *ev.Revision
		}
		bm := t.blocks[ev.SessionID]
		if bm == nil {
			bm = make(map[string]BlockInfo)
			t.blocks[ev.SessionID] = bm
		}
		for _, b := range ev.Added {
			if b.BlockID != "" {
				bm[b.BlockID] = b
			}
		}
		// Immediately evict removed and undo_close-detached blocks so stale
		// OSC 7501 status never lingers for 60s waiting for block_closed.
		for _, bid := range ev.Removed {
			delete(bm, bid)
			delete(t.statuses, bid)
		}
		for _, bid := range ev.Detached {
			if blk, ok := bm[bid]; ok {
				blk.Placement = "detached"
				blk.WindowID = ""
				blk.LayerID = ""
				bm[bid] = blk
			}
			delete(t.statuses, bid)
		}
		if ev.PlacedBlockIDs != nil {
			placedSet := make(map[string]struct{}, len(ev.PlacedBlockIDs))
			for _, bid := range ev.PlacedBlockIDs {
				placedSet[bid] = struct{}{}
			}
			for bid, blk := range bm {
				if _, ok := placedSet[bid]; !ok && blk.Placement == "placed" {
					blk.Placement = "detached"
					bm[bid] = blk
					delete(t.statuses, bid)
				}
			}
		}
		t.touchClientLocked(ev.ClientID, at)

	case "active_window_changed":
		t.touchClientLocked(ev.ClientID, at)

	case "program_status_changed":
		if ev.BlockID == "" || ev.Record == nil {
			return
		}
		rec := *ev.Record
		if rec.ID == "" {
			rec.ID = ev.ID
		}
		rm := t.statuses[ev.BlockID]
		if rm == nil {
			rm = make(map[string]ProgramStatusRecord)
			t.statuses[ev.BlockID] = rm
		}
		rm[rec.ID] = rec

	case "program_status_removed":
		if ev.BlockID == "" {
			return
		}
		if len(ev.IDs) == 0 {
			delete(t.statuses, ev.BlockID)
			return
		}
		rm := t.statuses[ev.BlockID]
		if rm == nil {
			return
		}
		for _, id := range ev.IDs {
			delete(rm, id)
		}
		if len(rm) == 0 {
			delete(t.statuses, ev.BlockID)
		}

	case "client_joined", "client_changed":
		if ev.Client == nil || ev.Client.ClientID == "" {
			return
		}
		c := *ev.Client
		t.clients[c.ClientID] = c
		if c.IsConnectedApp() {
			t.clientLastActive[c.ClientID] = at
			if at.After(t.lastActivityAt) {
				t.lastActivityAt = at
			}
		}

	case "client_left":
		if ev.ClientID == "" {
			return
		}
		delete(t.clients, ev.ClientID)
		delete(t.clientLastActive, ev.ClientID)
	}
}

func (t *StateTracker) touchClientLocked(clientID string, at time.Time) {
	if clientID != "" {
		if c, ok := t.clients[clientID]; ok && c.IsConnectedApp() {
			t.clientLastActive[clientID] = at
			if at.After(t.lastActivityAt) {
				t.lastActivityAt = at
			}
			return
		}
	}
	// If no specific client_id was attached to a layout event, still update
	// aggregate activity whenever at least one interactive app client is online.
	for _, c := range t.clients {
		if c.IsConnectedApp() {
			if at.After(t.lastActivityAt) {
				t.lastActivityAt = at
			}
			return
		}
	}
}

// Sessions returns a sorted copy of all known Rex sessions.
func (t *StateTracker) Sessions() []SessionInfo {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]SessionInfo, 0, len(t.sessions))
	for _, s := range t.sessions {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}

// SessionByLabel finds a known session matching label.
func (t *StateTracker) SessionByLabel(label string) (SessionInfo, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, s := range t.sessions {
		if s.Label == label {
			return s, true
		}
	}
	return SessionInfo{}, false
}

// PlacedBlocks returns all currently placed (non-detached) blocks in sessionID.
func (t *StateTracker) PlacedBlocks(sessionID string) []BlockInfo {
	t.mu.RLock()
	defer t.mu.RUnlock()
	bm := t.blocks[sessionID]
	out := make([]BlockInfo, 0, len(bm))
	for _, b := range bm {
		if b.Placement == "placed" {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BlockID < out[j].BlockID })
	return out
}

// Block returns the tracked metadata for blockID in sessionID.
func (t *StateTracker) Block(sessionID, blockID string) (BlockInfo, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	b, ok := t.blocks[sessionID][blockID]
	return b, ok
}

// ProgramStatuses returns all tracked OSC 7501 records for blockID, sorted by ID.
func (t *StateTracker) ProgramStatuses(blockID string) []ProgramStatusRecord {
	t.mu.RLock()
	defer t.mu.RUnlock()
	rm := t.statuses[blockID]
	out := make([]ProgramStatusRecord, 0, len(rm))
	for _, r := range rm {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ConnectedAppClients returns all connected interactive Rex app clients.
func (t *StateTracker) ConnectedAppClients() []ClientInfo {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var out []ClientInfo
	for _, c := range t.clients {
		if c.IsConnectedApp() {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ClientID < out[j].ClientID })
	return out
}

// ActivitySnapshot evaluates whether any local or Rex Remote interactive client
// is connected and active within idleThreshold. Used by Attention Router to mute
// external IM pushes while the user is working from Mac mini, MacBook, or iOS.
func (t *StateTracker) ActivitySnapshot(now time.Time, idleThreshold time.Duration) ClientActivitySnapshot {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	t.mu.RLock()
	defer t.mu.RUnlock()

	snap := ClientActivitySnapshot{
		LastActivityAt: t.lastActivityAt,
	}
	for _, c := range t.clients {
		if !c.IsConnectedApp() {
			continue
		}
		snap.ConnectedApps = append(snap.ConnectedApps, c)
		if idleThreshold <= 0 {
			snap.ActiveAppCount++
			continue
		}
		if last, ok := t.clientLastActive[c.ClientID]; ok && !last.IsZero() && now.Sub(last) <= idleThreshold {
			snap.ActiveAppCount++
		}
	}
	sort.Slice(snap.ConnectedApps, func(i, j int) bool {
		return snap.ConnectedApps[i].ClientID < snap.ConnectedApps[j].ClientID
	})
	snap.ConnectedAppCount = len(snap.ConnectedApps)
	if snap.ConnectedAppCount > 0 {
		if snap.ActiveAppCount > 0 {
			snap.AnyActive = true
		} else if idleThreshold > 0 && !t.lastActivityAt.IsZero() && now.Sub(t.lastActivityAt) <= idleThreshold {
			snap.AnyActive = true
		}
	}
	return snap
}

// IsAnyClientActive reports whether at least one interactive Rex client (local
// or remote) is connected and active within idleThreshold.
func (t *StateTracker) IsAnyClientActive(now time.Time, idleThreshold time.Duration) bool {
	return t.ActivitySnapshot(now, idleThreshold).AnyActive
}

// ObserverConfig configures the single persistent `rex --autostart=false do --all -`
// subprocess manager.
type ObserverConfig struct {
	RexBinary              string
	Script                 string
	InitialBackoff         time.Duration
	MaxBackoff             time.Duration
	MaxConsecutiveFailures int // 0 means retry indefinitely until ctx is canceled.
	Runner                 CommandRunner
	Tracker                *StateTracker
	Now                    func() time.Time
	Sleep                  func(context.Context, time.Duration) error
	OnEvent                func(ObserverEvent)
	OnError                func(error)
}

// Observer manages a single persistent `rex do --all -` Lua observer process
// with exponential backoff reconnection and synchronized state tracking.
type Observer struct {
	cfg     ObserverConfig
	tracker *StateTracker
}

// NewObserver constructs an Observer with sane defaults.
func NewObserver(cfg ObserverConfig) *Observer {
	if strings.TrimSpace(cfg.RexBinary) == "" {
		cfg.RexBinary = "rex"
	}
	if cfg.Script == "" {
		cfg.Script = rexassets.ObserverLua
	}
	if cfg.InitialBackoff <= 0 {
		cfg.InitialBackoff = defaultInitialBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultMaxBackoff
	}
	if cfg.MaxBackoff < cfg.InitialBackoff {
		cfg.MaxBackoff = cfg.InitialBackoff
	}
	if cfg.Runner == nil {
		cfg.Runner = ExecRunner{}
	}
	if cfg.Tracker == nil {
		cfg.Tracker = NewStateTracker()
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.Sleep == nil {
		cfg.Sleep = defaultSleep
	}
	return &Observer{
		cfg:     cfg,
		tracker: cfg.Tracker,
	}
}

// Tracker returns the synchronized StateTracker fed by this observer.
func (o *Observer) Tracker() *StateTracker {
	return o.tracker
}

// Run starts and supervises the single persistent observer subprocess until ctx
// is canceled or MaxConsecutiveFailures is reached.
func (o *Observer) Run(ctx context.Context) error {
	backoff := o.cfg.InitialBackoff
	failures := 0

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		sawEvent, err := o.runOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if sawEvent {
			backoff = o.cfg.InitialBackoff
			failures = 0
		} else {
			failures++
		}

		if err != nil && o.cfg.OnError != nil {
			o.cfg.OnError(err)
		}

		if o.cfg.MaxConsecutiveFailures > 0 && failures >= o.cfg.MaxConsecutiveFailures {
			if err == nil {
				err = errors.New("rexbridge: observer exited repeatedly without emitting events")
			}
			return fmt.Errorf("rexbridge: observer failed after %d consecutive attempts: %w", failures, err)
		}

		if sleepErr := o.cfg.Sleep(ctx, backoff); sleepErr != nil {
			return sleepErr
		}
		backoff *= 2
		if backoff > o.cfg.MaxBackoff {
			backoff = o.cfg.MaxBackoff
		}
	}
}

func (o *Observer) runOnce(ctx context.Context) (bool, error) {
	procCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	proc, err := o.cfg.Runner.Start(procCtx, CommandSpec{
		Name: o.cfg.RexBinary,
		Args: []string{"--autostart=false", "do", "--all", "-"},
	})
	if err != nil {
		return false, fmt.Errorf("start rex observer: %w", err)
	}

	// Ensure cancellation terminates the subprocess promptly.
	doneCh := make(chan struct{})
	go func() {
		select {
		case <-procCtx.Done():
			_ = proc.Kill()
		case <-doneCh:
		}
	}()
	defer close(doneCh)

	// Feed observer.lua via stdin and close EOF so `rex do -` starts listening.
	if stdin := proc.Stdin(); stdin != nil {
		if _, werr := io.WriteString(stdin, o.cfg.Script); werr != nil {
			_ = stdin.Close()
			_ = proc.Kill()
			_ = proc.Wait()
			return false, fmt.Errorf("write observer script: %w", werr)
		}
		_ = stdin.Close()
	}

	// Drain stderr concurrently so the child never blocks on a full stderr pipe.
	var stderrBuf strings.Builder
	var stderrWG sync.WaitGroup
	if stderr := proc.Stderr(); stderr != nil {
		stderrWG.Add(1)
		go func() {
			defer stderrWG.Done()
			_, _ = io.Copy(&stderrBuf, io.LimitReader(stderr, 64*1024))
		}()
	}

	sawEvent := false
	if stdout := proc.Stdout(); stdout != nil {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), maxObserverLineBytes)
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(strings.TrimSpace(string(line))) == 0 {
				continue
			}
			ev, perr := ParseObserverLine(line)
			if perr != nil {
				if o.cfg.OnError != nil {
					o.cfg.OnError(perr)
				}
				continue
			}
			sawEvent = true
			o.tracker.Apply(ev, o.cfg.Now())
			if o.cfg.OnEvent != nil {
				o.cfg.OnEvent(ev)
			}
		}
		if scanErr := scanner.Err(); scanErr != nil && procCtx.Err() == nil && o.cfg.OnError != nil {
			o.cfg.OnError(fmt.Errorf("read observer stdout: %w", scanErr))
		}
	}

	stderrWG.Wait()
	waitErr := proc.Wait()
	if waitErr != nil && ctx.Err() == nil {
		stderrText := strings.TrimSpace(stderrBuf.String())
		if stderrText != "" {
			return sawEvent, fmt.Errorf("rex observer exited: %w (stderr: %s)", waitErr, stderrText)
		}
		return sawEvent, fmt.Errorf("rex observer exited: %w", waitErr)
	}
	return sawEvent, nil
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
