package realtime

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Authorizer says whether a person may follow one topic of a kind, such as
// one event's chat. Features register theirs; a kind nobody registered
// can't be joined.
type Authorizer func(ctx context.Context, userID, id string) (bool, error)

// Hub knows every socket open on this instance and the topics each one
// follows, and hands each published event to the sockets following it.
type Hub struct {
	pool        *pgxpool.Pool
	mu          sync.RWMutex
	topics      map[string]map[*client]struct{}
	clients     map[*client]struct{}
	perUser     map[string]int
	authorizers map[string]Authorizer
	closed      bool
	listening   chan struct{}
	listenOnce  sync.Once
	// SessionCheckEvery is how often each socket checks its session is
	// still live. Set it before sockets connect.
	SessionCheckEvery time.Duration
}

func NewHub(pool *pgxpool.Pool) *Hub {
	return &Hub{
		pool: pool, topics: map[string]map[*client]struct{}{}, clients: map[*client]struct{}{},
		perUser: map[string]int{}, authorizers: map[string]Authorizer{}, listening: make(chan struct{}),
		SessionCheckEvery: time.Minute,
	}
}

// Listening is closed once the hub first starts hearing published events.
func (h *Hub) Listening() <-chan struct{} { return h.listening }

// Authorize registers who may follow topics "<kind>:<id>". Call it at
// start-up, before sockets connect.
func (h *Hub) Authorize(kind string, authorizer Authorizer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.authorizers[kind] = authorizer
}

func (h *Hub) authorizer(kind string) (Authorizer, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	authorizer, ok := h.authorizers[kind]
	return authorizer, ok
}

// Run listens for published events until ctx ends. If the listening
// connection drops, every socket is told to resync, because events may
// have been missed in between.
func (h *Hub) Run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := h.listen(ctx)
		if ctx.Err() != nil {
			return
		}
		slog.Warn("realtime listener stopped; reconnecting", "error", err)
		h.broadcastResync()
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (h *Hub) listen(ctx context.Context) error {
	pooled, err := h.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	// The connection stays in LISTEN mode, so it leaves the pool for good.
	conn := pooled.Hijack()
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
		return err
	}
	h.listenOnce.Do(func() { close(h.listening) })
	for {
		notification, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		h.dispatch([]byte(notification.Payload))
	}
}

func (h *Hub) dispatch(payload []byte) {
	var head struct {
		Topic string `json:"topic"`
		From  string `json:"from"`
	}
	if err := json.Unmarshal(payload, &head); err != nil || head.Topic == "" {
		slog.Warn("realtime: dropping an event without a topic")
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.topics[head.Topic] {
		if head.From != "" && c.blocks(head.From) {
			continue
		}
		c.enqueue(payload)
	}
}

// following reports whether a socket already follows a topic.
func (h *Hub) following(c *client, topic string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := c.topics[topic]
	return ok
}

// topicsOf is a copy of the topics a socket follows.
func (h *Hub) topicsOf(c *client) []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	topics := make([]string, 0, len(c.topics))
	for topic := range c.topics {
		topics = append(topics, topic)
	}
	return topics
}

func (h *Hub) broadcastResync() {
	payload, _ := json.Marshal(map[string]string{"type": "resync"})
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		c.enqueue(payload)
	}
}

// add registers a socket and follows its owner's topic. It refuses when
// the hub is shutting down or the person has too many sockets open here.
func (h *Hub) add(c *client) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.perUser[c.userID] >= maxSocketsPerUser {
		return false
	}
	h.clients[c] = struct{}{}
	h.perUser[c.userID]++
	h.subscribeLocked(c, UserTopic(c.userID))
	return true
}

func (h *Hub) remove(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[c]; !ok {
		return
	}
	delete(h.clients, c)
	if h.perUser[c.userID]--; h.perUser[c.userID] <= 0 {
		delete(h.perUser, c.userID)
	}
	for topic := range c.topics {
		h.unsubscribeLocked(c, topic)
	}
}

func (h *Hub) subscribe(c *client, topic string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, already := c.topics[topic]; already {
		return true
	}
	if len(c.topics) >= maxTopicsPerSocket {
		return false
	}
	h.subscribeLocked(c, topic)
	return true
}

func (h *Hub) subscribeLocked(c *client, topic string) {
	if h.topics[topic] == nil {
		h.topics[topic] = map[*client]struct{}{}
	}
	h.topics[topic][c] = struct{}{}
	c.topics[topic] = struct{}{}
}

func (h *Hub) unsubscribe(c *client, topic string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.unsubscribeLocked(c, topic)
}

func (h *Hub) unsubscribeLocked(c *client, topic string) {
	delete(c.topics, topic)
	if followers := h.topics[topic]; followers != nil {
		delete(followers, c)
		if len(followers) == 0 {
			delete(h.topics, topic)
		}
	}
}

// Shutdown tells every socket the server is going away, so apps reconnect
// to another instance. The HTTP server's own shutdown doesn't reach
// sockets, which have left it.
func (h *Hub) Shutdown() {
	h.mu.Lock()
	h.closed = true
	clients := make([]*client, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()
	for _, c := range clients {
		c.close(closeGoingAway, "The server is restarting. Reconnect.")
	}
}

// Connections is how many sockets are open on this instance.
func (h *Hub) Connections() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// splitTopic turns "event:<id>" into its kind and id.
func splitTopic(topic string) (kind, id string, ok bool) {
	kind, id, ok = strings.Cut(topic, ":")
	return kind, id, ok && kind != "" && id != ""
}
