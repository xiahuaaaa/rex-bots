package ipc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"rex-bots/internal/config"
)

// Server serves NDJSON JSON-RPC 2.0 requests and real-time event notifications
// over a local Unix domain socket with restrictive 0600 permissions.
type Server struct {
	sockPath string
	pidPath  string
	service  Service
	hub      *EventHub

	mu       sync.Mutex
	listener net.Listener
	conns    map[*connState]struct{}
	closed   bool
	started  bool
	baseCtx  context.Context
	cancel   context.CancelFunc

	wg sync.WaitGroup
}

type connState struct {
	conn    net.Conn
	writeMu sync.Mutex

	subMu sync.Mutex
	subs  map[string]*Subscription
}

func (c *connState) writeFrame(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.conn.Write(b)
	return err
}

func (c *connState) addSub(sub *Subscription) {
	c.subMu.Lock()
	c.subs[sub.ID] = sub
	c.subMu.Unlock()
}

func (c *connState) removeSub(id string) bool {
	c.subMu.Lock()
	sub, ok := c.subs[id]
	if ok {
		delete(c.subs, id)
	}
	c.subMu.Unlock()
	if ok {
		sub.Unsubscribe()
	}
	return ok
}

func (c *connState) cleanupSubs() {
	c.subMu.Lock()
	all := make([]*Subscription, 0, len(c.subs))
	for id, sub := range c.subs {
		all = append(all, sub)
		delete(c.subs, id)
	}
	c.subMu.Unlock()
	for _, sub := range all {
		sub.Unsubscribe()
	}
}

// NewServer constructs a Unix domain socket IPC server bound to sockPath.
// If hub is nil, a default EventHub is created automatically.
func NewServer(sockPath string, svc Service, hub *EventHub) (*Server, error) {
	if err := config.ValidateSocketPath(sockPath); err != nil {
		return nil, err
	}
	if hub == nil {
		hub = NewEventHub(defaultSubscriberBuffer)
	}
	return &Server{
		sockPath: sockPath,
		service:  svc,
		hub:      hub,
		conns:    make(map[*connState]struct{}),
	}, nil
}

// Hub returns the EventHub used by this server for broadcasting events.
func (s *Server) Hub() *EventHub {
	return s.hub
}

// SocketPath returns the bound Unix domain socket path.
func (s *Server) SocketPath() string {
	return s.sockPath
}

// SetPIDPath configures an optional daemon.pid lease path consulted by
// cleanStaleSocket before reclaiming an unresponsive socket file.
func (s *Server) SetPIDPath(pidPath string) {
	s.mu.Lock()
	s.pidPath = strings.TrimSpace(pidPath)
	s.mu.Unlock()
}

// CleanStaleSocket checks and removes a stale socket file using the configured
// PID lease path. Callers may invoke this before writing their own PID lease
// and calling Start so daemon.pid is guaranteed to exist before listen().
func (s *Server) CleanStaleSocket() error {
	s.mu.Lock()
	pidPath := s.pidPath
	s.mu.Unlock()
	return cleanStaleSocketWithPID(s.sockPath, pidPath)
}

// Start creates the Unix domain socket (0600 permissions inside a 0700 parent
// directory), safely removes stale sockets while refusing to clobber a live
// listener, and begins accepting client connections in the background.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return errors.New("ipc: server already started")
	}
	if s.closed {
		return errors.New("ipc: server already shut down")
	}

	if err := config.EnsureDir(filepath.Dir(s.sockPath), config.DirPerm); err != nil {
		return fmt.Errorf("ipc: prepare socket dir: %w", err)
	}
	if err := cleanStaleSocketWithPID(s.sockPath, s.pidPath); err != nil {
		return err
	}

	ln, err := net.Listen("unix", s.sockPath)
	if err != nil {
		return fmt.Errorf("ipc: listen unix %s: %w", s.sockPath, err)
	}
	if err := os.Chmod(s.sockPath, config.FilePerm); err != nil {
		_ = ln.Close()
		_ = os.Remove(s.sockPath)
		return fmt.Errorf("ipc: chmod socket 0600: %w", err)
	}

	baseCtx, cancel := context.WithCancel(ctx)
	s.listener = ln
	s.baseCtx = baseCtx
	s.cancel = cancel
	s.started = true

	s.wg.Add(1)
	go s.acceptLoop(ln)
	return nil
}

// Shutdown stops accepting new connections, closes active client connections
// and subscriptions, waits for handlers to drain until ctx expires, and
// removes the Unix socket file.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	wasStarted := s.started
	ln := s.listener
	cancel := s.cancel
	conns := make([]*connState, 0, len(s.conns))
	for cs := range s.conns {
		conns = append(conns, cs)
	}
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
	s.hub.Close()
	for _, cs := range conns {
		cs.cleanupSubs()
		_ = cs.conn.Close()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	var waitErr error
	select {
	case <-done:
	case <-ctx.Done():
		waitErr = ctx.Err()
	}

	// Only remove the socket file if this Server instance actually started and bound it.
	if wasStarted {
		if info, err := os.Lstat(s.sockPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			_ = os.Remove(s.sockPath)
		}
	}
	return waitErr
}

func cleanStaleSocket(sockPath string) error {
	return cleanStaleSocketWithPID(sockPath, "")
}

// CleanStaleSocketWithPID probes sockPath for a live listener and, if
// unresponsive, consults pidPath's PID+start-time lease before removing the
// stale socket file. A lease owned by the current process (os.Getpid()) is
// permitted to reclaim its own stale socket.
func CleanStaleSocketWithPID(sockPath, pidPath string) error {
	return cleanStaleSocketWithPID(sockPath, pidPath)
}

func cleanStaleSocketWithPID(sockPath, pidPath string) error {
	info, err := os.Lstat(sockPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("ipc: stat socket %s: %w", sockPath, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("ipc: refusing to overwrite non-socket file at %s", sockPath)
	}

	probe, dialErr := net.DialTimeout("unix", sockPath, 300*time.Millisecond)
	if dialErr == nil {
		_ = probe.Close()
		return fmt.Errorf("%w: %s", ErrSocketInUse, sockPath)
	}

	// Consult the PID+lstart owner lease before reclaiming the socket so a live
	// or indeterminate daemon process is never clobbered blindly.
	leasePath := strings.TrimSpace(pidPath)
	if leasePath == "" {
		siblingPID := filepath.Join(filepath.Dir(sockPath), "daemon.pid")
		if _, sErr := os.Stat(siblingPID); sErr == nil {
			leasePath = siblingPID
		}
	}
	if leasePath != "" {
		state, lease, inspectErr := config.InspectPIDLease(leasePath)
		switch state {
		case config.LeaseStateActive:
			if lease.PID != os.Getpid() {
				return fmt.Errorf("%w: %s (owner pid=%d still active)", ErrSocketInUse, sockPath, lease.PID)
			}
		case config.LeaseStateIndeterminate:
			return fmt.Errorf("ipc: refusing to delete socket %s: pid lease %s is indeterminate: %v", sockPath, leasePath, inspectErr)
		case config.LeaseStateDead:
			// Safe to reclaim stale socket.
		}
	}

	if err := os.Remove(sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("ipc: remove stale socket %s: %w", sockPath, err)
	}
	return nil
}

func (s *Server) acceptLoop(ln net.Listener) {
	defer s.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}

		cs := &connState{
			conn: conn,
			subs: make(map[string]*Subscription),
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.conns[cs] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)
		go s.serveConn(cs)
	}
}

const maxInFlightPerConn = 32

func (s *Server) serveConn(cs *connState) {
	defer s.wg.Done()

	connCtx, connCancel := context.WithCancel(s.baseCtx)
	var reqWG sync.WaitGroup
	sem := make(chan struct{}, maxInFlightPerConn)

	defer func() {
		connCancel()
		cs.cleanupSubs()
		_ = cs.conn.Close()
		reqWG.Wait()
		s.mu.Lock()
		delete(s.conns, cs)
		s.mu.Unlock()
	}()

	reader := bufio.NewReaderSize(cs.conn, 16*1024)
	for {
		line, err := readBoundedLine(reader, MaxMessageBytes)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return
			}
			if errors.Is(err, errLineTooLong) {
				_ = cs.writeFrame(Response{
					JSONRPC: JSONRPCVersion,
					ID:      json.RawMessage("null"),
					Error:   &RPCError{Code: CodeInvalidRequest, Message: "message exceeds maximum size"},
				})
				return
			}
			return
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}

		var req Request
		if err := json.Unmarshal(line, &req); err != nil {
			_ = cs.writeFrame(Response{
				JSONRPC: JSONRPCVersion,
				ID:      json.RawMessage("null"),
				Error:   &RPCError{Code: CodeParseError, Message: fmt.Sprintf("invalid JSON: %v", err)},
			})
			continue
		}
		if req.JSONRPC != JSONRPCVersion || strings.TrimSpace(req.Method) == "" {
			id := req.ID
			if len(bytes.TrimSpace(id)) == 0 {
				id = json.RawMessage("null")
			}
			_ = cs.writeFrame(Response{
				JSONRPC: JSONRPCVersion,
				ID:      id,
				Error:   &RPCError{Code: CodeInvalidRequest, Message: "jsonrpc must be '2.0' and method must be non-empty"},
			})
			continue
		}

		// Handle subscription control synchronously so Subscribe/Unsubscribe
		// ordering relative to subsequent frames on the same connection is deterministic.
		if req.Method == MethodEventsSubscribe || req.Method == MethodEventsUnsubscribe {
			if !s.handleRequest(connCtx, cs, req) {
				return
			}
			continue
		}

		// Dispatch regular (potentially blocking, e.g. dispatch.wait) RPCs
		// concurrently up to maxInFlightPerConn so they never head-of-line block.
		select {
		case sem <- struct{}{}:
		case <-connCtx.Done():
			return
		}
		reqCopy := req
		reqWG.Add(1)
		go func() {
			defer reqWG.Done()
			defer func() { <-sem }()
			_ = s.handleRequest(connCtx, cs, reqCopy)
		}()
	}
}

func (s *Server) handleRequest(ctx context.Context, cs *connState, req Request) bool {
	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	result, rpcErr := s.dispatch(ctx, cs, req.Method, req.Params)
	if isNotification {
		return true
	}

	resp := Response{
		JSONRPC: JSONRPCVersion,
		ID:      req.ID,
	}
	if rpcErr != nil {
		resp.Error = rpcErr
	} else {
		raw, mErr := json.Marshal(result)
		if mErr != nil {
			resp.Error = &RPCError{Code: CodeInternalError, Message: fmt.Sprintf("marshal result: %v", mErr)}
		} else {
			resp.Result = raw
		}
	}
	return cs.writeFrame(resp) == nil
}

func (s *Server) startSubscription(cs *connState, topics []string) SubscribeResult {
	sub, head := s.hub.Subscribe(topics)
	cs.addSub(sub)

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for ev := range sub.Events {
			notif := Notification{
				JSONRPC: JSONRPCVersion,
				Method:  ev.Type,
				Params:  ev,
			}
			if err := cs.writeFrame(notif); err != nil {
				cs.removeSub(sub.ID)
				return
			}
		}
	}()

	return SubscribeResult{
		SubscriptionID: sub.ID,
		HeadSeq:        head,
	}
}

func decodeParams[T any](raw json.RawMessage) (T, *RPCError) {
	var v T
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return v, nil
	}
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return v, &RPCError{Code: CodeInvalidParams, Message: fmt.Sprintf("invalid params: %v", err)}
	}
	return v, nil
}

func (s *Server) dispatch(ctx context.Context, cs *connState, method string, rawParams json.RawMessage) (any, *RPCError) {
	switch method {
	// --- Built-in subscription management ---
	case MethodEventsSubscribe:
		p, rpcErr := decodeParams[SubscribeParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		return s.startSubscription(cs, p.Topics), nil

	case MethodEventsUnsubscribe:
		p, rpcErr := decodeParams[UnsubscribeParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		if strings.TrimSpace(p.SubscriptionID) == "" {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "subscription_id is required"}
		}
		return OKResult{OK: cs.removeSub(p.SubscriptionID)}, nil

	// --- Dashboard / TUI / RexBridge (§3.4) ---
	case MethodSnapshotGet:
		if s.service.Dashboard == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[SnapshotParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dashboard.SnapshotGet(ctx, p)
		if err != nil {
			return nil, MapError(err)
		}
		if res != nil && res.HeadEventSeq == 0 {
			res.HeadEventSeq = s.hub.HeadSeq()
		}
		return res, nil

	case MethodItemDecide:
		if s.service.Dashboard == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ItemDecideParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dashboard.ItemDecide(ctx, p)
		return res, MapError(err)

	case MethodDispatchStepIn:
		if s.service.Dashboard == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[DispatchStepInParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dashboard.DispatchStepIn(ctx, p)
		return res, MapError(err)

	case MethodDispatchHandBack:
		if s.service.Dashboard == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[DispatchHandBackParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dashboard.DispatchHandBack(ctx, p)
		return res, MapError(err)

	case MethodDispatchOpenLeaf:
		if s.service.Dashboard == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[DispatchOpenLeafParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dashboard.DispatchOpenLeaf(ctx, p)
		return res, MapError(err)

	case MethodDispatchProgress:
		if s.service.Dashboard == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[DispatchProgressParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dashboard.DispatchProgress(ctx, p)
		return res, MapError(err)

	// --- P0 Delivery (merge / PR) ---
	case MethodItemMerge:
		if s.service.Delivery == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ItemMergeParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Delivery.ItemMerge(ctx, p)
		return res, MapError(err)

	case MethodItemCreatePR:
		if s.service.Delivery == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ItemCreatePRParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Delivery.ItemCreatePR(ctx, p)
		return res, MapError(err)

	// --- P0 Chief Inbox ---
	case MethodChiefInboxList:
		if s.service.ChiefInbox == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ChiefInboxListParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.ChiefInbox.ChiefInboxList(ctx, p)
		return res, MapError(err)

	case MethodChiefInboxAck:
		if s.service.ChiefInbox == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ChiefInboxAckParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.ChiefInbox.ChiefInboxAck(ctx, p)
		return res, MapError(err)

	case MethodChiefInboxWatermark:
		if s.service.ChiefInbox == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ChiefInboxWatermarkParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.ChiefInbox.ChiefInboxWatermark(ctx, p)
		return res, MapError(err)

	case MethodChiefInboxDeadLetters:
		if s.service.ChiefInbox == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ChiefInboxDeadLettersParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.ChiefInbox.ChiefInboxDeadLetters(ctx, p)
		return res, MapError(err)

	case MethodChiefInboxRequeue:
		if s.service.ChiefInbox == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ChiefInboxRequeueParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.ChiefInbox.ChiefInboxRequeue(ctx, p)
		return res, MapError(err)

	// --- Transactional Outbox Sync ---
	case MethodOutboxSince:
		if s.service.Outbox == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[OutboxSinceParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Outbox.OutboxSince(ctx, p)
		return res, MapError(err)

	// --- Episodic Transcript Archive Search ---
	case MethodHistorySearch:
		if s.service.History == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[HistorySearchParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.History.HistorySearch(ctx, p)
		return res, MapError(err)

	// --- P1 External Watches ---
	case MethodWatchAdd:
		if s.service.Watches == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[WatchAddParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Watches.WatchAdd(ctx, p)
		return res, MapError(err)

	case MethodWatchList:
		if s.service.Watches == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[WatchListParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Watches.WatchList(ctx, p)
		return res, MapError(err)

	case MethodWatchRemove:
		if s.service.Watches == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[WatchRemoveParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Watches.WatchRemove(ctx, p)
		return res, MapError(err)

	case MethodWatchPoll:
		if s.service.Watches == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[WatchPollParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Watches.WatchPoll(ctx, p)
		return res, MapError(err)

	// --- P2 Permission Policies ---
	case MethodPolicyRuleList:
		if s.service.Policy == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[PolicyRuleListParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Policy.PolicyRuleList(ctx, p)
		return res, MapError(err)

	case MethodPolicyRuleRevoke:
		if s.service.Policy == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[PolicyRuleRevokeParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Policy.PolicyRuleRevoke(ctx, p)
		return res, MapError(err)

	case MethodSpaceSetPolicy:
		if s.service.Policy == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[SpaceSetPolicyParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Policy.SpaceSetPolicy(ctx, p)
		return res, MapError(err)

	// --- P2/P3 Local Precheck Cron ---
	case MethodCronAdd:
		if s.service.Cron == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[CronAddParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Cron.CronAdd(ctx, p)
		return res, MapError(err)

	case MethodCronList:
		if s.service.Cron == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[CronListParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Cron.CronList(ctx, p)
		return res, MapError(err)

	case MethodCronToggle:
		if s.service.Cron == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[CronToggleParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Cron.CronToggle(ctx, p)
		return res, MapError(err)

	case MethodCronRunNow:
		if s.service.Cron == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[CronRunNowParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Cron.CronRunNow(ctx, p)
		return res, MapError(err)

	// --- P3 Channel Status / Test ---
	case MethodChannelStatus:
		if s.service.Channels == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ChannelStatusParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Channels.ChannelStatus(ctx, p)
		return res, MapError(err)

	case MethodChannelTest:
		if s.service.Channels == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ChannelTestParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Channels.ChannelTest(ctx, p)
		return res, MapError(err)

	// --- chief-ctl 1: space ---
	case MethodSpaceCreate:
		if s.service.Spaces == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[SpaceCreateParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Spaces.SpaceCreate(ctx, p)
		return res, MapError(err)

	case MethodSpaceList:
		if s.service.Spaces == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[SpaceListParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Spaces.SpaceList(ctx, p)
		return res, MapError(err)

	case MethodSpaceContextWrite:
		if s.service.Spaces == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[SpaceContextWriteParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Spaces.SpaceContextWrite(ctx, p)
		return res, MapError(err)

	// --- chief-ctl 2: working_state ---
	case MethodStateAdd:
		if s.service.State == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[StateAddParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.State.StateAdd(ctx, p)
		return res, MapError(err)

	case MethodStateSupersede:
		if s.service.State == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[StateSupersedeParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.State.StateSupersede(ctx, p)
		return res, MapError(err)

	case MethodStateDone:
		if s.service.State == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[StateDoneParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.State.StateDone(ctx, p)
		return res, MapError(err)

	case MethodStateList:
		if s.service.State == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[StateListParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.State.StateList(ctx, p)
		return res, MapError(err)

	// --- chief-ctl 3: item ---
	case MethodItemCreate:
		if s.service.Items == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ItemCreateParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Items.ItemCreate(ctx, p)
		return res, MapError(err)

	case MethodItemSetNeedsYou:
		if s.service.Items == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ItemSetNeedsYouParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Items.ItemSetNeedsYou(ctx, p)
		return res, MapError(err)

	case MethodItemClose:
		if s.service.Items == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ItemCloseParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Items.ItemClose(ctx, p)
		return res, MapError(err)

	case MethodItemList:
		if s.service.Items == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ItemListParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Items.ItemList(ctx, p)
		return res, MapError(err)

	// --- chief-ctl 4-8: dispatch ---
	case MethodDispatchStart:
		if s.service.Dispatches == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[DispatchStartParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dispatches.DispatchStart(ctx, p)
		return res, MapError(err)

	case MethodDispatchReview:
		if s.service.Dispatches == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[DispatchReviewParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dispatches.DispatchReview(ctx, p)
		return res, MapError(err)

	case MethodDispatchClaimVerdict:
		if s.service.Dispatches == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[DispatchClaimVerdictParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dispatches.DispatchClaimVerdict(ctx, p)
		return res, MapError(err)

	case MethodDispatchRework:
		if s.service.Dispatches == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[DispatchReworkParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dispatches.DispatchRework(ctx, p)
		return res, MapError(err)

	case MethodDispatchStatus:
		if s.service.Dispatches == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[DispatchStatusParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dispatches.DispatchStatus(ctx, p)
		return res, MapError(err)

	case MethodDispatchWait:
		if s.service.Dispatches == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[DispatchWaitParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Dispatches.DispatchWait(ctx, p)
		return res, MapError(err)

	// --- Phase 2 L3 reserved: chief.* ---
	case MethodChiefPrompt:
		if s.service.Chief == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ChiefPromptParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Chief.ChiefPrompt(ctx, p)
		return res, MapError(err)

	case MethodChiefStream:
		if s.service.Chief == nil {
			return nil, MapError(ErrNotImplemented)
		}
		p, rpcErr := decodeParams[ChiefStreamParams](rawParams)
		if rpcErr != nil {
			return nil, rpcErr
		}
		res, err := s.service.Chief.ChiefStream(ctx, p)
		if err != nil {
			return nil, MapError(err)
		}
		if res == nil || res.SubscriptionID == "" {
			sub := s.startSubscription(cs, []string{EventChiefStream})
			return &ChiefStreamResult{
				SubscriptionID: sub.SubscriptionID,
				HeadSeq:        sub.HeadSeq,
			}, nil
		}
		return res, nil

	default:
		return nil, &RPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("unknown method %q", method)}
	}
}

var errLineTooLong = errors.New("ipc: line exceeds max message size")

func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > maxBytes {
			// Drain remainder of oversized line only if needed; caller closes connection.
			return nil, errLineTooLong
		}
		if err == nil {
			return buf, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(buf) > 0 {
			return buf, nil
		}
		return nil, err
	}
}
