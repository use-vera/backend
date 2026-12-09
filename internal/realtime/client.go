package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/use-vera/backend/internal/realtime/realtimedb"
)

const (
	maxSocketsPerUser  = 10
	maxTopicsPerSocket = 50
	// A client only sends small control messages.
	maxIncoming = 4 << 10
	// Events waiting for a slow socket. Past this it's closed; the app
	// reconnects and refetches rather than fall ever further behind.
	sendBuffer   = 64
	pingEvery    = 25 * time.Second
	writeTimeout = 10 * time.Second

	closeGoingAway   = websocket.StatusGoingAway
	closeSessionEnds = websocket.StatusCode(4001)
	closeTooSlow     = websocket.StatusCode(4008)
	closeTooMany     = websocket.StatusCode(4009)
)

var uuidLike = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type client struct {
	hub       *Hub
	conn      *websocket.Conn
	userID    string
	sessionID string
	send      chan []byte
	topics    map[string]struct{} // guarded by hub.mu
	closeOnce sync.Once
	done      chan struct{}
}

// enqueue hands an event to the socket without ever blocking the hub.
func (c *client) enqueue(payload []byte) {
	select {
	case <-c.done:
	case c.send <- payload:
	default:
		go c.close(closeTooSlow, "Too far behind. Reconnect and refetch.")
	}
}

func (c *client) close(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		close(c.done)
		c.hub.remove(c)
		c.conn.Close(code, reason)
	})
}

// message is what a client may send: follow or stop following a topic.
type message struct {
	Type  string `json:"type"`
	Topic string `json:"topic"`
}

type reply struct {
	Type    string `json:"type"`
	Topic   string `json:"topic,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Data    any    `json:"data,omitempty"`
}

func (c *client) reply(r reply) {
	encoded, _ := json.Marshal(r)
	c.enqueue(encoded)
}

// serve runs the socket until it closes. Reading happens here; writing in
// its own goroutine, the only one that writes to the connection.
func (c *client) serve(ctx context.Context, queries *realtimedb.Queries) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go c.writeLoop(ctx)
	go c.watchSession(ctx, queries)

	c.reply(reply{Type: "ready", Data: map[string]any{"userId": c.userID, "topics": []string{UserTopic(c.userID)}}})
	for {
		_, raw, err := c.conn.Read(ctx)
		if err != nil {
			status := websocket.CloseStatus(err)
			if status == -1 && !errors.Is(err, context.Canceled) {
				slog.Debug("realtime: read ended", "error", err)
			}
			c.close(websocket.StatusNormalClosure, "")
			return
		}
		var m message
		if err := json.Unmarshal(raw, &m); err != nil {
			c.reply(reply{Type: "error", Code: "BAD_MESSAGE", Message: "Send JSON: {\"type\": \"subscribe\", \"topic\": \"...\"}."})
			continue
		}
		c.handle(ctx, m)
	}
}

func (c *client) handle(ctx context.Context, m message) {
	topic := strings.ToLower(strings.TrimSpace(m.Topic))
	switch m.Type {
	case "ping":
		c.reply(reply{Type: "pong"})
	case "unsubscribe":
		if topic == UserTopic(c.userID) {
			return // a socket always hears its owner's news
		}
		c.hub.unsubscribe(c, topic)
		c.reply(reply{Type: "unsubscribed", Topic: topic})
	case "subscribe":
		kind, id, ok := splitTopic(topic)
		authorize, known := c.hub.authorizer(kind)
		if !ok || !known || !uuidLike.MatchString(id) {
			c.reply(reply{Type: "error", Topic: topic, Code: "UNKNOWN_TOPIC", Message: "That topic doesn't exist."})
			return
		}
		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		allowed, err := authorize(checkCtx, c.userID, id)
		cancel()
		switch {
		case err != nil:
			slog.Error("realtime: checking a subscription", "kind", kind, "error", err)
			c.reply(reply{Type: "error", Topic: topic, Code: "INTERNAL", Message: "Try again shortly."})
		case !allowed:
			// Not allowed and doesn't exist look the same.
			c.reply(reply{Type: "error", Topic: topic, Code: "UNKNOWN_TOPIC", Message: "That topic doesn't exist."})
		case !c.hub.subscribe(c, topic):
			c.reply(reply{Type: "error", Topic: topic, Code: "TOO_MANY_TOPICS", Message: "Leave a topic before joining another."})
		default:
			c.reply(reply{Type: "subscribed", Topic: topic})
		}
	default:
		c.reply(reply{Type: "error", Code: "BAD_MESSAGE", Message: "Only subscribe, unsubscribe and ping are understood."})
	}
}

func (c *client) writeLoop(ctx context.Context) {
	ticker := time.NewTicker(pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ctx.Done():
			return
		case payload := <-c.send:
			writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.conn.Write(writeCtx, websocket.MessageText, payload)
			cancel()
			if err != nil {
				c.close(closeTooSlow, "Couldn't keep up.")
				return
			}
		case <-ticker.C:
			// Pings find dead connections that never said goodbye (a phone
			// that lost signal), which TCP alone can take hours to notice.
			pingCtx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.conn.Ping(pingCtx)
			cancel()
			if err != nil {
				c.close(websocket.StatusGoingAway, "No answer to ping.")
				return
			}
		}
	}
}

// watchSession closes the socket soon after its session ends: signing out,
// signing out everywhere, or deleting the account.
func (c *client) watchSession(ctx context.Context, queries *realtimedb.Queries) {
	ticker := time.NewTicker(c.hub.SessionCheckEvery)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			live, err := queries.SessionLive(checkCtx, realtimedb.SessionLiveParams{SessionID: c.sessionID, UserID: c.userID})
			cancel()
			if err != nil {
				// A database blip doesn't end a socket; the next check runs.
				slog.Warn("realtime: checking a socket's session", "error", err)
				continue
			}
			if !live {
				c.close(closeSessionEnds, "Signed out.")
				return
			}
		}
	}
}
