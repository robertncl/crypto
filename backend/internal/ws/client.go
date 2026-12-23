package ws

import (
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	writeWait      = 10 * time.Second
	pongWait       = 60 * time.Second
	pingPeriod     = (pongWait * 9) / 10
	maxMessageSize = 4096
	sendBuffer     = 256
	// maxSubscriptions caps how many topics one connection may hold, bounding
	// per-client memory so a single socket cannot exhaust the hub.
	maxSubscriptions = 256
)

// privateChannels are user-scoped; the hub topic is suffixed with the client's
// user id so users only ever receive their own private stream.
var privateChannels = map[string]bool{
	"orders":        true,
	"balances":      true,
	"walletTxns":    true,
	"perpOrders":    true,
	"positions":     true,
	"earnPositions": true,
}

// Client is a single WebSocket connection.
type Client struct {
	hub    *Hub
	conn   *websocket.Conn
	send   chan []byte
	userID int64 // 0 if unauthenticated

	session Session
	ended   chan struct{} // closed when the session is over
	endOnce sync.Once
}

// Session is the login a connection was opened with. The zero value is an
// anonymous connection.
type Session struct {
	UserID  int64
	Key     string            // identifies the session to Hub.CloseSession
	Expires time.Time         // when its token stops being valid
	Revoked func(string) bool // reports whether the session with this key was ended
}

// end asks the write pump to close the connection because its session is over.
func (c *Client) end() { c.endOnce.Do(func() { close(c.ended) }) }

// clientMsg is an inbound control message.
type clientMsg struct {
	Op       string   `json:"op"` // subscribe | unsubscribe
	Channels []string `json:"channels"`
}

// Serve registers a new client and runs its read/write pumps until disconnect.
// An authenticated connection is closed when its token expires or its session is
// revoked: the token is only checked during the handshake, so otherwise an open
// socket would keep receiving the user's private streams long after the REST API
// stopped accepting the token.
func Serve(hub *Hub, conn *websocket.Conn, session Session) {
	c := &Client{hub: hub, conn: conn, send: make(chan []byte, sendBuffer), userID: session.UserID,
		session: session, ended: make(chan struct{})}
	hub.register(c)
	// A logout between the handshake's token check and register found nothing to
	// close, so check again now that CloseSession can see this connection.
	if session.Revoked != nil && session.Revoked(session.Key) {
		c.end()
	}
	go c.writePump()
	c.readPump()
}

// resolveTopic maps a client-facing channel name to an internal hub topic,
// scoping private channels to this client's user id. Returns ("", false) if the
// client may not subscribe.
//
// A private channel may only be requested by its bare name (e.g. "balances");
// the server then appends the authenticated user id to form the hub topic
// ("balances:<uid>"). A client must never be able to name a user-scoped topic
// directly: subscribing to "balances:42" would otherwise route another user's
// private stream to this connection. So any channel whose prefix (before the
// first ':') is a private channel is rejected outright, authenticated or not.
func (c *Client) resolveTopic(channel string) (string, bool) {
	if privateChannels[channel] {
		if c.userID == 0 {
			return "", false
		}
		return channel + ":" + strconv.FormatInt(c.userID, 10), true
	}
	if prefix, _, found := strings.Cut(channel, ":"); found && privateChannels[prefix] {
		return "", false // attempt to name a user-scoped private topic directly
	}
	return channel, true
}

func (c *Client) readPump() {
	defer func() {
		c.hub.remove(c)
		_ = c.conn.Close()
	}()
	c.conn.SetReadLimit(maxMessageSize)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})
	// Track this connection's active topics so we can enforce a per-client cap.
	// Only this goroutine touches it, so no lock is needed.
	subscribed := map[string]struct{}{}
	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		var msg clientMsg
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		for _, ch := range msg.Channels {
			topic, ok := c.resolveTopic(ch)
			if !ok {
				continue
			}
			switch msg.Op {
			case "subscribe":
				if _, already := subscribed[topic]; !already && len(subscribed) >= maxSubscriptions {
					continue // refuse to exceed the per-connection cap
				}
				c.hub.subscribe(c, topic)
				subscribed[topic] = struct{}{}
			case "unsubscribe":
				c.hub.unsubscribe(c, topic)
				delete(subscribed, topic)
			}
		}
	}
}

func (c *Client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()
	var expired <-chan time.Time // nil (never fires) for anonymous connections
	if !c.session.Expires.IsZero() {
		t := time.NewTimer(time.Until(c.session.Expires))
		defer t.Stop()
		expired = t.C
	}
	closeSession := func(reason string) {
		_ = c.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason),
			time.Now().Add(writeWait))
	}
	for {
		select {
		case <-expired:
			closeSession("session expired")
			return
		case <-c.ended:
			closeSession("logged out")
			return
		case msg, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, nil)
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
