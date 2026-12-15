// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPrivateIntroduction(t *testing.T) {
	code := invite()
	if len(code) != 20 || parseCode(code[:5]+" - "+code[5:]) != code || parseCode(code[1:]) != "" || parseCode(code[1:]+"x") != "" {
		t.Fatal(code)
	}
	key, err := newInvitation(code)
	if err != nil {
		t.Fatal(err)
	}
	other, err := newInvitation(invite())
	if err != nil {
		t.Fatal(err)
	}
	desc := intro{"offer", strings.Repeat("1", 32), "candidate for 192.0.2.5"}
	frame, err := key.publish(desc)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(frame, []byte(desc.SDP)) || bytes.Contains(frame, []byte(code)) {
		t.Fatal("visible invitation")
	}
	wire := bytes.Replace(frame, []byte(`["EVENT",`), []byte(`["EVENT","q2",`), 1)
	if got, ok := key.read(wire, "offer"); !ok || got != desc {
		t.Fatal("valid event rejected")
	}
	if _, ok := key.read(wire, "answer"); ok {
		t.Fatal("echo accepted")
	}
	other.topic = key.topic
	if _, ok := other.read(wire, "offer"); ok {
		t.Fatal("wrong code accepted")
	}
	for _, field := range []string{"sig", "content", "id", "pubkey"} {
		bad := bytes.Replace(wire, []byte(`"`+field+`":"`), []byte(`"`+field+`":"X`), 1)
		if _, ok := key.read(bad, "offer"); ok {
			t.Fatalf("tampered %s", field)
		}
	}
}

// An ephemeral Nostr relay. Reject four of five WebSockets, broadcast to
// current subscriptions only, and record everything the relay gets to see.
type relay struct {
	mu          sync.Mutex
	clients     map[*websocket.Conn]string
	bad, events int
	traffic     bytes.Buffer
}

func (r *relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path != "/live" {
		r.mu.Lock()
		r.bad++
		r.mu.Unlock()
		http.Error(w, "unavailable", 503)
		return
	}
	c, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
	if err != nil {
		return
	}
	defer func() { r.mu.Lock(); delete(r.clients, c); r.mu.Unlock(); c.Close() }()
	for {
		_, data, err := c.ReadMessage()
		if err != nil {
			return
		}
		var parts []json.RawMessage
		if json.Unmarshal(data, &parts) != nil || len(parts) < 2 {
			return
		}
		r.mu.Lock()
		r.traffic.Write(data)
		switch string(parts[0]) {
		case `"REQ"`:
			var f struct {
				Topics []string `json:"#t"`
			}
			if len(parts) == 3 && json.Unmarshal(parts[2], &f) == nil && len(f.Topics) == 1 {
				r.clients[c] = f.Topics[0]
			}
		case `"EVENT"`:
			r.events++
			var e envelope
			if json.Unmarshal(parts[1], &e) == nil && len(e.Tags) > 0 && len(e.Tags[0]) > 1 {
				for client, topic := range r.clients {
					if topic == e.Tags[0][1] {
						client.WriteJSON([]any{"EVENT", "q2", e})
					}
				}
			}
		}
		r.mu.Unlock()
	}
}
func (r *relay) counts() (int, int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.clients), r.bad, r.events
}
func testNetwork(t *testing.T) (network, *relay) {
	r := &relay{clients: map[*websocket.Conn]string{}}
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	base := "ws" + strings.TrimPrefix(srv.URL, "http")
	n := network{loopback: true, relays: []string{base + "/live"}}
	for i := 0; i < 4; i++ {
		n.relays = append(n.relays, fmt.Sprintf("%s/down%d", base, i))
	}
	return n, r
}

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if fn() {
			return
		}
	}
	t.Fatal("timed out waiting for " + what)
}

func TestCancelPair(t *testing.T) {
	n, r := testNetwork(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := n.pair(ctx, true, invite(), func(string) {}); done <- err }()
	waitFor(t, "subscription", func() bool { clients, _, _ := r.counts(); return clients == 1 })
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("paired alone")
		}
	case <-time.After(time.Second):
		t.Fatal("cancel stalled")
	}
	waitFor(t, "close", func() bool { clients, _, _ := r.counts(); return clients == 0 })
}
