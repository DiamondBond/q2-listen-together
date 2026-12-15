// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mendsec/cpace"
)

func TestRoomCode(t *testing.T) {
	for range 100 {
		code := invite()
		if len(code) != 5 || parseCode(strings.ToLower(code)) != code {
			t.Fatal(code)
		}
	}
	for _, bad := range []string{"", "ABCD", "ABCDEF", "A1BCD", "AB CD", "ABCDE1", "00000", "12345678901234567890"} {
		if parseCode(bad) != "" {
			t.Fatal("accepted", bad)
		}
	}
	if parseCode(" b7k3m ") != "B7K3M" {
		t.Fatal("case insensitive entry")
	}
}

func TestPrivateIntroduction(t *testing.T) {
	const code = "B7K3M"
	key, err := newInvitation(code)
	if err != nil {
		t.Fatal(err)
	}
	other, err := newInvitation(code)
	if err != nil {
		t.Fatal(err)
	}
	session := strings.Repeat("1", 32)
	a, hello, err := cpace.NewInitiator(key.config(code, session))
	if err != nil {
		t.Fatal(err)
	}
	wrong, _ := newInvitation("B7K3N")
	if wrong.topic != key.topic {
		t.Fatal("secret characters leaked through the relay filter")
	}
	_, badReply, err := cpace.NewResponder(wrong.config("B7K3N", session), hello)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = a.Finish(badReply); err == nil {
		t.Fatal("accepted a different code")
	}
	a, hello, err = cpace.NewInitiator(key.config(code, session))
	if err != nil {
		t.Fatal(err)
	}
	b, reply, err := cpace.NewResponder(other.config(code, session), hello)
	if err != nil {
		t.Fatal(err)
	}
	confirm, guest, err := a.Finish(reply)
	if err != nil {
		t.Fatal(err)
	}
	host, err := b.Finish(confirm)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Finish(confirm); err == nil {
		t.Fatal("confirmation replay")
	}
	if key.unlock(guest, "wrong signer") == nil {
		t.Fatal("identity not bound")
	}
	if key.unlock(guest, fmt.Sprintf("%x", other.config(code, session).AD)) != nil ||
		other.unlock(host, fmt.Sprintf("%x", key.config(code, session).AD)) != nil || key.match != other.match {
		t.Fatal("key agreement")
	}
	const sdp = "candidate for 192.0.2.5"
	desc := key.seal("offer", session, sdp, confirm)
	frame, err := key.publish(desc)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(desc.Body, []byte(sdp)) || bytes.Contains(frame, []byte(sdp)) {
		t.Fatal("visible invitation")
	}
	wire := bytes.Replace(frame, []byte(`["EVENT",`), []byte(`["EVENT","q2",`), 1)
	got, ok := other.read(wire, "offer")
	if !ok {
		t.Fatal("valid event rejected")
	}
	if plain, err := other.open(got); err != nil || plain != sdp {
		t.Fatal("wrong SDP")
	}
	got.Body[0] ^= 1
	if _, err := other.open(got); err == nil {
		t.Fatal("tampered SDP")
	}
	if _, ok := other.read(wire, "answer"); ok {
		t.Fatal("echo accepted")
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
	go func() { _, err := n.pair(ctx, true, invite(), func(string, time.Time) {}); done <- err }()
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

func TestWrongCodeExposesNoSDP(t *testing.T) {
	n, r := testNetwork(t)
	host, guest := newDevice(t, n), newDevice(t, n)
	host.ask("host")
	code := host.ask("menu").Rows[0].Title
	waitFor(t, "subscription", func() bool { active, _, _ := r.counts(); return active == 1 })
	wrong := code[:4] + "A"
	if wrong == code {
		wrong = code[:4] + "B"
	}
	guest.ask("join", strings.ToLower(wrong))
	waitFor(t, "code rejection", func() bool { return guest.has("Codes did not match") })
	if host.has("Connected") || len(host.loaded())+len(guest.loaded()) != 0 {
		t.Fatal("wrong code paired")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, line := range bytes.Split(bytes.ReplaceAll(r.traffic.Bytes(), []byte("]["), []byte("]\n[")), []byte("\n")) {
		var frame []json.RawMessage
		if json.Unmarshal(line, &frame) != nil {
			t.Fatal("bad relay frame")
		}
		if string(frame[0]) != `"EVENT"` {
			continue
		}
		var e envelope
		var v intro
		if json.Unmarshal(frame[1], &e) != nil {
			t.Fatal("bad event")
		}
		wire, err := base64.StdEncoding.DecodeString(e.Content)
		if err != nil || json.Unmarshal(wire, &v) != nil || len(v.Body) != 0 || (v.Role != "hello" && v.Role != "reply") {
			t.Fatal("SDP sent before confirmation")
		}
	}
}

func TestCancelStalledRelay(t *testing.T) {
	// TCP connected, but no HTTP upgrade response. The relay should not
	// hold up a successful direct link or the network error page.
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		close(started)
		select {
		case <-req.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	r := subscribe(t.Context(), []string{"ws" + strings.TrimPrefix(server.URL, "http")}, "topic")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no upgrade request")
	}
	before := time.Now()
	r.close()
	if duration := time.Since(before); duration > time.Second {
		t.Fatalf("blocked on a relay for %v", duration)
	}
}
