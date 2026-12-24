package ws

import (
	"testing"
	"time"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (h *Hub) hasClient(c *Client) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.rooms[c.ConversationID][c]
	return ok
}

// assertHubWorks fails if the hub goroutine can no longer deliver messages.
func assertHubWorks(t *testing.T, h *Hub) {
	t.Helper()
	c := &Client{Hub: h, Send: make(chan []byte, 1), ConversationID: 99}
	h.Register <- c
	waitFor(t, "registration", func() bool { return h.hasClient(c) })
	h.Broadcast(99, "ping")
	select {
	case <-c.Send:
	case <-time.After(2 * time.Second):
		t.Fatal("hub stopped delivering messages")
	}
}

func TestSlowClientEvictedThenUnregistered(t *testing.T) {
	h := NewHub()
	slow := &Client{Hub: h, Send: make(chan []byte, 1), ConversationID: 1}
	h.Register <- slow
	waitFor(t, "registration", func() bool { return h.hasClient(slow) })

	h.Broadcast(1, "fills the buffer")
	h.Broadcast(1, "overflows it")
	waitFor(t, "eviction", func() bool { return !h.hasClient(slow) })

	h.Unregister <- slow // what ReadPump does once the connection closes
	assertHubWorks(t, h)
}

func TestUnregisterBeforeRegister(t *testing.T) {
	h := NewHub()
	c := &Client{Hub: h, Send: make(chan []byte, 1), ConversationID: 1}
	h.Unregister <- c
	if _, open := <-c.Send; open {
		t.Fatal("Send should be closed")
	}
	h.Register <- c
	assertHubWorks(t, h)
	if h.hasClient(c) {
		t.Fatal("a closed client must not be registered")
	}
}
