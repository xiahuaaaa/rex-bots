package ipc

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const defaultSubscriberBuffer = 128

// Subscription represents one active event stream subscriber on an EventHub.
type Subscription struct {
	ID     string
	Events <-chan Event

	hub *EventHub
}

// Unsubscribe removes the subscription from its hub and closes its channel.
func (s *Subscription) Unsubscribe() {
	if s == nil || s.hub == nil {
		return
	}
	s.hub.unsubscribe(s.ID)
}

type subscriberEntry struct {
	id     string
	topics map[string]struct{} // empty => match all topics
	ch     chan Event
}

func (e *subscriberEntry) matches(topic string) bool {
	if len(e.topics) == 0 {
		return true
	}
	_, ok := e.topics[topic]
	return ok
}

// EventHub broadcasts daemon state changes to connected IPC subscribers without
// blocking publishers on slow clients.
type EventHub struct {
	seq      atomic.Uint64
	subSeq   atomic.Uint64
	dropped  atomic.Uint64
	bufSize  int
	mu       sync.RWMutex
	closed   bool
	subs     map[string]*subscriberEntry
}

// NewEventHub constructs a new EventHub with a per-subscriber channel buffer.
func NewEventHub(bufferSize int) *EventHub {
	if bufferSize <= 0 {
		bufferSize = defaultSubscriberBuffer
	}
	return &EventHub{
		bufSize: bufferSize,
		subs:    make(map[string]*subscriberEntry),
	}
}

// HeadSeq returns the latest published event sequence number.
func (h *EventHub) HeadSeq() uint64 {
	return h.seq.Load()
}

// SubscriberCount returns the number of currently active subscriptions.
func (h *EventHub) SubscriberCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}

// DroppedCount returns the total number of events dropped due to full subscriber buffers.
func (h *EventHub) DroppedCount() uint64 {
	return h.dropped.Load()
}

// Subscribe registers a new subscriber filtered to topics (empty = all events).
func (h *EventHub) Subscribe(topics []string) (*Subscription, uint64) {
	id := fmt.Sprintf("sub_%d", h.subSeq.Add(1))
	ch := make(chan Event, h.bufSize)

	var topicSet map[string]struct{}
	if len(topics) > 0 {
		topicSet = make(map[string]struct{}, len(topics))
		for _, t := range topics {
			if t != "" {
				topicSet[t] = struct{}{}
			}
		}
	}

	h.mu.Lock()
	head := h.seq.Load()
	if h.closed {
		close(ch)
		h.mu.Unlock()
		return &Subscription{ID: id, Events: ch, hub: h}, head
	}
	h.subs[id] = &subscriberEntry{
		id:     id,
		topics: topicSet,
		ch:     ch,
	}
	h.mu.Unlock()

	return &Subscription{ID: id, Events: ch, hub: h}, head
}

func (h *EventHub) unsubscribe(id string) {
	h.mu.Lock()
	entry, ok := h.subs[id]
	if ok {
		delete(h.subs, id)
		close(entry.ch)
	}
	h.mu.Unlock()
}

// Publish marshals data and broadcasts an Event to all matching subscribers.
// Delivery is non-blocking: slow consumers drop events rather than stalling the daemon.
func (h *EventHub) Publish(eventType string, data any) (Event, error) {
	var raw json.RawMessage
	if data != nil {
		if existing, ok := data.(json.RawMessage); ok {
			raw = existing
		} else {
			b, err := json.Marshal(data)
			if err != nil {
				return Event{}, fmt.Errorf("ipc: marshal event %q: %w", eventType, err)
			}
			raw = b
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return Event{
			Seq:       h.seq.Load(),
			Type:      eventType,
			Timestamp: time.Now().UTC(),
			Data:      raw,
		}, nil
	}

	// Assign sequence and enqueue under the lock so subscribers always observe
	// events in strictly monotonic Seq order with zero race against Close().
	ev := Event{
		Seq:       h.seq.Add(1),
		Type:      eventType,
		Timestamp: time.Now().UTC(),
		Data:      raw,
	}
	for _, sub := range h.subs {
		if !sub.matches(eventType) {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			h.dropped.Add(1)
		}
	}
	return ev, nil
}

// Close closes all active subscriber channels and prevents new subscriptions.
func (h *EventHub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	for id, sub := range h.subs {
		close(sub.ch)
		delete(h.subs, id)
	}
	h.mu.Unlock()
}
