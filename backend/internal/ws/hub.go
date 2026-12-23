// Package ws implements a topic-based WebSocket fan-out hub. Producers (the
// matching engine, market-data service, wallet) call Publish; connected clients
// subscribe to topics and receive JSON envelopes.
package ws

import (
	"encoding/json"
	"sync"
)

// Envelope is the wire format pushed to clients: a channel name plus a payload.
type Envelope struct {
	Channel string `json:"channel"`
	Data    any    `json:"data"`
}

// Hub tracks subscriptions and routes published messages to interested clients.
type Hub struct {
	mu     sync.RWMutex
	topics map[string]map[*Client]struct{} // topic -> set of clients
	// sessions holds the open connections of each logged-in session, so a logout
	// can close them.
	sessions map[string]map[*Client]struct{}
}

func NewHub() *Hub {
	return &Hub{topics: map[string]map[*Client]struct{}{}, sessions: map[string]map[*Client]struct{}{}}
}

func (h *Hub) subscribe(c *Client, topic string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.topics[topic]
	if set == nil {
		set = map[*Client]struct{}{}
		h.topics[topic] = set
	}
	set[c] = struct{}{}
}

func (h *Hub) unsubscribe(c *Client, topic string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if set := h.topics[topic]; set != nil {
		delete(set, c)
		if len(set) == 0 {
			delete(h.topics, topic)
		}
	}
}

// register records an authenticated connection under its session.
func (h *Hub) register(c *Client) {
	if c.session.Key == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.sessions[c.session.Key]
	if set == nil {
		set = map[*Client]struct{}{}
		h.sessions[c.session.Key] = set
	}
	set[c] = struct{}{}
}

// CloseSession ends every connection opened with the given session.
func (h *Hub) CloseSession(key string) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.sessions[key] {
		c.end()
	}
}

// remove drops a client from every topic (called on disconnect).
func (h *Hub) remove(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if set := h.sessions[c.session.Key]; set != nil {
		delete(set, c)
		if len(set) == 0 {
			delete(h.sessions, c.session.Key)
		}
	}
	for topic, set := range h.topics {
		delete(set, c)
		if len(set) == 0 {
			delete(h.topics, topic)
		}
	}
}

// HasSubscribers reports whether anyone is listening to topic. Producers whose
// payload is expensive to build (a balance query, a depth snapshot) check it
// first. A client that subscribes just after the check misses one update, the
// same as if it had subscribed just after the publish.
func (h *Hub) HasSubscribers(topic string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.topics[topic]) > 0
}

// Publish encodes data once and delivers it to every client subscribed to topic.
// Slow clients whose buffers are full are skipped (their connection will be
// reaped by the write pump), so a stalled consumer can never block producers.
func (h *Hub) Publish(topic string, data any) {
	if !h.HasSubscribers(topic) {
		return // don't encode a message nobody will receive
	}
	payload, err := json.Marshal(Envelope{Channel: topic, Data: data})
	if err != nil {
		return
	}
	h.mu.RLock()
	set := h.topics[topic]
	clients := make([]*Client, 0, len(set))
	for c := range set {
		clients = append(clients, c)
	}
	h.mu.RUnlock()
	for _, c := range clients {
		select {
		case c.send <- payload:
		default:
			// Buffer full: drop this message for the slow client.
		}
	}
}
