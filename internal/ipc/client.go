package ipc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"

	"rex-bots/internal/store"
)

// Client is a concurrency-safe NDJSON JSON-RPC 2.0 client over a Unix socket.
// It multiplexes concurrent RPC requests and server-pushed event notifications
// on a single connection.
type Client struct {
	conn    net.Conn
	writeMu sync.Mutex

	nextID atomic.Uint64

	pendingMu sync.Mutex
	pending   map[string]chan Response
	closed    bool

	events   chan Event
	done     chan struct{}
	closeErr error
}

// Dial connects to a running rex-bots IPC server at sockPath.
func Dial(ctx context.Context, sockPath string) (*Client, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("ipc: dial %s: %w", sockPath, err)
	}
	c := &Client{
		conn:    conn,
		pending: make(map[string]chan Response),
		events:  make(chan Event, defaultSubscriberBuffer),
		done:    make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// Events returns the channel delivering server-pushed real-time events for any
// active subscriptions on this connection. The channel is closed when the
// connection terminates.
func (c *Client) Events() <-chan Event {
	return c.events
}

// Done is closed when the underlying connection exits.
func (c *Client) Done() <-chan struct{} {
	return c.done
}

// Close closes the client connection and wakes all pending callers.
func (c *Client) Close() error {
	c.pendingMu.Lock()
	already := c.closed
	c.closed = true
	c.pendingMu.Unlock()
	if already {
		return nil
	}
	err := c.conn.Close()
	<-c.done
	return err
}

// Call invokes method with params using an auto-generated numeric JSON-RPC ID
// and decodes the result into out (if non-nil).
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	id := json.RawMessage(strconv.FormatUint(c.nextID.Add(1), 10))
	resp, err := c.CallRaw(ctx, id, method, params)
	if err != nil {
		return err
	}
	if resp.Error != nil {
		return resp.Error
	}
	if out != nil && len(bytes.TrimSpace(resp.Result)) > 0 {
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return fmt.Errorf("ipc: unmarshal %s result: %w", method, err)
		}
	}
	return nil
}

// CallRaw sends a JSON-RPC 2.0 request using an explicit json.RawMessage ID
// (numeric or string) and returns the raw Response frame.
func (c *Client) CallRaw(ctx context.Context, rawID json.RawMessage, method string, params any) (Response, error) {
	trimmedID := bytes.TrimSpace(rawID)
	if len(trimmedID) == 0 || !json.Valid(trimmedID) {
		return Response{}, fmt.Errorf("ipc: invalid raw json-rpc id %q", string(rawID))
	}
	idKey := canonicalIDKey(trimmedID)

	var rawParams json.RawMessage
	if params != nil {
		if existing, ok := params.(json.RawMessage); ok {
			rawParams = existing
		} else {
			b, err := json.Marshal(params)
			if err != nil {
				return Response{}, fmt.Errorf("ipc: marshal params for %s: %w", method, err)
			}
			rawParams = b
		}
	}

	req := Request{
		JSONRPC: JSONRPCVersion,
		ID:      trimmedID,
		Method:  method,
		Params:  rawParams,
	}
	frame, err := json.Marshal(req)
	if err != nil {
		return Response{}, fmt.Errorf("ipc: marshal request %s: %w", method, err)
	}
	frame = append(frame, '\n')

	respCh := make(chan Response, 1)
	c.pendingMu.Lock()
	if c.closed {
		c.pendingMu.Unlock()
		return Response{}, ErrClientClosed
	}
	if _, dup := c.pending[idKey]; dup {
		c.pendingMu.Unlock()
		return Response{}, fmt.Errorf("ipc: duplicate in-flight request id %s", idKey)
	}
	c.pending[idKey] = respCh
	c.pendingMu.Unlock()

	c.writeMu.Lock()
	_, wErr := c.conn.Write(frame)
	c.writeMu.Unlock()
	if wErr != nil {
		c.pendingMu.Lock()
		delete(c.pending, idKey)
		c.pendingMu.Unlock()
		return Response{}, fmt.Errorf("ipc: write request %s: %w", method, wErr)
	}

	select {
	case resp, ok := <-respCh:
		if !ok {
			return Response{}, ErrClientClosed
		}
		return resp, nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, idKey)
		c.pendingMu.Unlock()
		return Response{}, ctx.Err()
	case <-c.done:
		return Response{}, ErrClientClosed
	}
}

func (c *Client) readLoop() {
	defer func() {
		c.pendingMu.Lock()
		c.closed = true
		for id, ch := range c.pending {
			close(ch)
			delete(c.pending, id)
		}
		c.pendingMu.Unlock()
		close(c.events)
		close(c.done)
	}()

	reader := bufio.NewReaderSize(c.conn, 16*1024)
	for {
		line, err := readBoundedLine(reader, MaxMessageBytes)
		if err != nil {
			c.closeErr = err
			return
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}

		var envelope struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
			Result  json.RawMessage `json:"result"`
			Error   *RPCError       `json:"error"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			continue
		}

		// Server-pushed notification (no id, has method).
		if len(bytes.TrimSpace(envelope.ID)) == 0 && envelope.Method != "" {
			var ev Event
			if err := json.Unmarshal(envelope.Params, &ev); err != nil {
				ev = Event{Type: envelope.Method, Data: envelope.Params}
			}
			if ev.Type == "" {
				ev.Type = envelope.Method
			}
			select {
			case c.events <- ev:
			default:
				// Avoid stalling RPC responses if caller stops draining Events().
			}
			continue
		}

		idKey := canonicalIDKey(envelope.ID)
		c.pendingMu.Lock()
		ch, ok := c.pending[idKey]
		if ok {
			delete(c.pending, idKey)
		}
		c.pendingMu.Unlock()
		if ok {
			ch <- Response{
				JSONRPC: envelope.JSONRPC,
				ID:      envelope.ID,
				Result:  envelope.Result,
				Error:   envelope.Error,
			}
		}
	}
}

func canonicalIDKey(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	var dst bytes.Buffer
	if err := json.Compact(&dst, trimmed); err == nil {
		return dst.String()
	}
	return string(trimmed)
}

// --- Typed convenience wrappers for callers (TUI, RexBridge, chief-ctl) ---

func (c *Client) SnapshotGet(ctx context.Context, p SnapshotParams) (*SnapshotResult, error) {
	var out SnapshotResult
	if err := c.Call(ctx, MethodSnapshotGet, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) SubscribeEvents(ctx context.Context, topics ...string) (*SubscribeResult, error) {
	var out SubscribeResult
	if err := c.Call(ctx, MethodEventsSubscribe, SubscribeParams{Topics: topics}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UnsubscribeEvents(ctx context.Context, subID string) error {
	var out OKResult
	return c.Call(ctx, MethodEventsUnsubscribe, UnsubscribeParams{SubscriptionID: subID}, &out)
}

func (c *Client) ItemDecide(ctx context.Context, p ItemDecideParams) (*ItemDecideResult, error) {
	var out ItemDecideResult
	if err := c.Call(ctx, MethodItemDecide, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DispatchStepIn(ctx context.Context, dispatchID string) (*DispatchStepInResult, error) {
	var out DispatchStepInResult
	if err := c.Call(ctx, MethodDispatchStepIn, DispatchStepInParams{DispatchID: dispatchID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DispatchHandBack(ctx context.Context, p DispatchHandBackParams) (*DispatchHandBackResult, error) {
	var out DispatchHandBackResult
	if err := c.Call(ctx, MethodDispatchHandBack, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DispatchOpenLeaf(ctx context.Context, p DispatchOpenLeafParams) (*DispatchOpenLeafResult, error) {
	var out DispatchOpenLeafResult
	if err := c.Call(ctx, MethodDispatchOpenLeaf, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DispatchProgress(ctx context.Context, p DispatchProgressParams) (*DispatchProgressResult, error) {
	var out DispatchProgressResult
	if err := c.Call(ctx, MethodDispatchProgress, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ItemMerge(ctx context.Context, p ItemMergeParams) (*ItemMergeResult, error) {
	var out ItemMergeResult
	if err := c.Call(ctx, MethodItemMerge, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ItemCreatePR(ctx context.Context, p ItemCreatePRParams) (*ItemCreatePRResult, error) {
	var out ItemCreatePRResult
	if err := c.Call(ctx, MethodItemCreatePR, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ChiefInboxList(ctx context.Context, p ChiefInboxListParams) (*ChiefInboxListResult, error) {
	var out ChiefInboxListResult
	if err := c.Call(ctx, MethodChiefInboxList, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ChiefInboxAck(ctx context.Context, id string) error {
	var out OKResult
	return c.Call(ctx, MethodChiefInboxAck, ChiefInboxAckParams{ID: id}, &out)
}

func (c *Client) ChiefInboxWatermark(ctx context.Context, p ChiefInboxWatermarkParams) (*ChiefInboxWatermarkResult, error) {
	var out ChiefInboxWatermarkResult
	if err := c.Call(ctx, MethodChiefInboxWatermark, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ChiefInboxDeadLetters(ctx context.Context, p ChiefInboxDeadLettersParams) (*ChiefInboxListResult, error) {
	var out ChiefInboxListResult
	if err := c.Call(ctx, MethodChiefInboxDeadLetters, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ChiefInboxRequeue(ctx context.Context, id string) (*store.ChiefInboxEntry, error) {
	var out store.ChiefInboxEntry
	if err := c.Call(ctx, MethodChiefInboxRequeue, ChiefInboxRequeueParams{ID: id}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) OutboxSince(ctx context.Context, p OutboxSinceParams) (*OutboxSinceResult, error) {
	var out OutboxSinceResult
	if err := c.Call(ctx, MethodOutboxSince, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) HistorySearch(ctx context.Context, p HistorySearchParams) (*HistorySearchResult, error) {
	var out HistorySearchResult
	if err := c.Call(ctx, MethodHistorySearch, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) WatchAdd(ctx context.Context, p WatchAddParams) (*store.ExternalWatch, error) {
	var out store.ExternalWatch
	if err := c.Call(ctx, MethodWatchAdd, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) WatchList(ctx context.Context, p WatchListParams) (*WatchListResult, error) {
	var out WatchListResult
	if err := c.Call(ctx, MethodWatchList, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) WatchRemove(ctx context.Context, id string) error {
	var out OKResult
	return c.Call(ctx, MethodWatchRemove, WatchRemoveParams{ID: id}, &out)
}

func (c *Client) WatchPoll(ctx context.Context, p WatchPollParams) (*WatchPollResult, error) {
	var out WatchPollResult
	if err := c.Call(ctx, MethodWatchPoll, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) PolicyRuleList(ctx context.Context, p PolicyRuleListParams) (*PolicyRuleListResult, error) {
	var out PolicyRuleListResult
	if err := c.Call(ctx, MethodPolicyRuleList, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) PolicyRuleRevoke(ctx context.Context, id string) error {
	var out OKResult
	return c.Call(ctx, MethodPolicyRuleRevoke, PolicyRuleRevokeParams{ID: id}, &out)
}

func (c *Client) SpaceSetPolicy(ctx context.Context, p SpaceSetPolicyParams) (*store.Space, error) {
	var out store.Space
	if err := c.Call(ctx, MethodSpaceSetPolicy, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) CronAdd(ctx context.Context, p CronAddParams) (*store.CronJob, error) {
	var out store.CronJob
	if err := c.Call(ctx, MethodCronAdd, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) CronList(ctx context.Context, p CronListParams) (*CronListResult, error) {
	var out CronListResult
	if err := c.Call(ctx, MethodCronList, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) CronToggle(ctx context.Context, p CronToggleParams) (*store.CronJob, error) {
	var out store.CronJob
	if err := c.Call(ctx, MethodCronToggle, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) CronRunNow(ctx context.Context, idOrName string) (*CronRunNowResult, error) {
	var out CronRunNowResult
	if err := c.Call(ctx, MethodCronRunNow, CronRunNowParams{IDOrName: idOrName}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ChannelStatus(ctx context.Context, p ChannelStatusParams) (*ChannelStatusResult, error) {
	var out ChannelStatusResult
	if err := c.Call(ctx, MethodChannelStatus, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ChannelTest(ctx context.Context, p ChannelTestParams) (*ChannelTestResult, error) {
	var out ChannelTestResult
	if err := c.Call(ctx, MethodChannelTest, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) SpaceCreate(ctx context.Context, p SpaceCreateParams) (*store.Space, error) {
	var out store.Space
	if err := c.Call(ctx, MethodSpaceCreate, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) SpaceList(ctx context.Context, p SpaceListParams) (*SpaceListResult, error) {
	var out SpaceListResult
	if err := c.Call(ctx, MethodSpaceList, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) SpaceContextWrite(ctx context.Context, p SpaceContextWriteParams) (*SpaceContextWriteResult, error) {
	var out SpaceContextWriteResult
	if err := c.Call(ctx, MethodSpaceContextWrite, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) StateAdd(ctx context.Context, p StateAddParams) (*store.WorkingState, error) {
	var out store.WorkingState
	if err := c.Call(ctx, MethodStateAdd, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) StateSupersede(ctx context.Context, p StateSupersedeParams) (*store.WorkingState, error) {
	var out store.WorkingState
	if err := c.Call(ctx, MethodStateSupersede, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) StateDone(ctx context.Context, id string) error {
	var out OKResult
	return c.Call(ctx, MethodStateDone, StateDoneParams{ID: id}, &out)
}

func (c *Client) StateList(ctx context.Context, p StateListParams) (*StateListResult, error) {
	var out StateListResult
	if err := c.Call(ctx, MethodStateList, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ItemCreate(ctx context.Context, p ItemCreateParams) (*store.Item, error) {
	var out store.Item
	if err := c.Call(ctx, MethodItemCreate, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ItemSetNeedsYou(ctx context.Context, p ItemSetNeedsYouParams) (*store.Item, error) {
	var out store.Item
	if err := c.Call(ctx, MethodItemSetNeedsYou, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ItemClose(ctx context.Context, p ItemCloseParams) (*store.Item, error) {
	var out store.Item
	if err := c.Call(ctx, MethodItemClose, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ItemList(ctx context.Context, p ItemListParams) (*ItemListResult, error) {
	var out ItemListResult
	if err := c.Call(ctx, MethodItemList, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DispatchStart(ctx context.Context, p DispatchStartParams) (*store.Dispatch, error) {
	var out store.Dispatch
	if err := c.Call(ctx, MethodDispatchStart, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DispatchReview(ctx context.Context, p DispatchReviewParams) (*DispatchReviewResult, error) {
	var out DispatchReviewResult
	if err := c.Call(ctx, MethodDispatchReview, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DispatchClaimVerdict(ctx context.Context, p DispatchClaimVerdictParams) (*DispatchClaimVerdictResult, error) {
	var out DispatchClaimVerdictResult
	if err := c.Call(ctx, MethodDispatchClaimVerdict, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DispatchRework(ctx context.Context, p DispatchReworkParams) (*store.Dispatch, error) {
	var out store.Dispatch
	if err := c.Call(ctx, MethodDispatchRework, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DispatchStatus(ctx context.Context, p DispatchStatusParams) (*DispatchStatusResult, error) {
	var out DispatchStatusResult
	if err := c.Call(ctx, MethodDispatchStatus, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) DispatchWait(ctx context.Context, p DispatchWaitParams) (*DispatchStatusResult, error) {
	var out DispatchStatusResult
	if err := c.Call(ctx, MethodDispatchWait, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ChiefPrompt(ctx context.Context, p ChiefPromptParams) (*ChiefPromptResult, error) {
	var out ChiefPromptResult
	if err := c.Call(ctx, MethodChiefPrompt, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ChiefStream(ctx context.Context, p ChiefStreamParams) (*ChiefStreamResult, error) {
	var out ChiefStreamResult
	if err := c.Call(ctx, MethodChiefStream, p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CloseErr returns the underlying read error if the connection exited unexpectedly.
func (c *Client) CloseErr() error {
	select {
	case <-c.done:
		if errors.Is(c.closeErr, net.ErrClosed) {
			return nil
		}
		return c.closeErr
	default:
		return nil
	}
}
