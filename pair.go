// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/mendsec/cpace"
	"github.com/pion/ice/v4"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
	"github.com/pion/webrtc/v4"
)

type network struct {
	relays      []string
	stun        []string
	loopback    bool
	transport   transport.Net
	directLimit time.Duration
}

var internet = network{
	relays: []string{"wss://relay.damus.io", "wss://nos.lol", "wss://relay.primal.net", "wss://relay.snort.social", "wss://nostr.mom"},
	stun:   []string{"stun:stun.cloudflare.com:3478", "stun:stun.l.google.com:19302"},
}

var (
	errLink    = errors.New("Connection lost")
	errDirect  = errors.New("A network may block direct UDP")
	errAddress = errors.New("No public address found")
	errGather  = errors.New("Network address lookup timed out")
	errSecure  = errors.New("Could not secure the direct link")
	errAnswer  = errors.New("No reply from the host")
)

// Pion starts the STUN timeout after resolving each server name. Bound
// resolution separately so a slow DNS response cannot hold up gathering
// or make closing the peer wait for a full resolver retry cycle.
type iceNet struct {
	transport.Net
	ctx context.Context
}

func (n iceNet) ResolveUDPAddr(network, address string) (*net.UDPAddr, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if net.ParseIP(host) != nil {
		return n.Net.ResolveUDPAddr(network, address)
	}
	ctx, cancel := context.WithTimeout(n.ctx, 2500*time.Millisecond)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, strings.Replace(network, "udp", "ip", 1), host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errAddress
	}
	return n.Net.ResolveUDPAddr(network, net.JoinHostPort(ips[0].Unmap().String(), port))
}

// Only use this to explain a failed check. LAN-only candidates can work.
func publicCandidate(sdp string) bool {
	for line := range strings.SplitSeq(sdp, "\n") {
		if !strings.HasPrefix(line, "a=candidate:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 8 {
			ip := net.ParseIP(fields[4])
			if ip.IsGlobalUnicast() && !ip.IsPrivate() {
				return true
			}
		}
	}
	return false
}

type link struct {
	pc       *webrtc.PeerConnection
	dc       *webrtc.DataChannel
	match    secret
	incoming chan message
	lost     chan struct{}
}

func (l *link) send(m message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return errLink
	}
	return l.sendBytes(b)
}

func (l *link) sendBytes(b []byte) error {
	if len(b) > 8192 || l.dc.BufferedAmount() > 512<<10 || l.dc.Send(b) != nil {
		return errLink
	}
	return nil
}
func (l *link) fail() {
	select {
	case l.lost <- struct{}{}:
	default:
	}
}

func (n network) pair(parent context.Context, host bool, code string, report func(string, time.Time)) (*link, error) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()
	key, err := newInvitation(code)
	if err != nil {
		return nil, err
	}
	r := subscribe(ctx, n.relays, key.topic)
	defer r.close()
	var settings webrtc.SettingEngine
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	settings.SetSTUNGatherTimeout(2500 * time.Millisecond)
	// Keep trying while the other player gathers its addresses or waits
	// for an answer to be retransmitted through the introduction relay.
	settings.SetICEMaxBindingRequests(100)
	settings.SetIncludeLoopbackCandidate(n.loopback)
	if n.transport == nil {
		n.transport, err = stdnet.NewNet()
		if err != nil {
			return nil, err
		}
	}
	settings.SetNet(iceNet{n.transport, ctx})
	settings.SetSCTPMaxReceiveBufferSize(256 << 10)
	settings.SetSCTPMaxMessageSize(8192)
	var config webrtc.Configuration
	if len(n.stun) > 0 {
		config.ICEServers = []webrtc.ICEServer{{URLs: n.stun}}
	}
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(config)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			pc.Close()
		}
	}()
	// Both sides open exactly one reliable, ordered data channel. No tracks.
	negotiated, id := true, uint16(0)
	dc, err := pc.CreateDataChannel("listen-v1", &webrtc.DataChannelInit{Negotiated: &negotiated, ID: &id})
	if err != nil {
		return nil, err
	}
	l := &link{pc: pc, dc: dc, incoming: make(chan message, 96), lost: make(chan struct{}, 1)}
	ready := make(chan struct{})
	reachable := make(chan struct{}, 1)
	pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		if state == webrtc.ICEConnectionStateConnected || state == webrtc.ICEConnectionStateCompleted {
			select {
			case reachable <- struct{}{}:
			default:
			}
		}
	})
	dc.OnOpen(func() { close(ready) })
	dc.OnClose(l.fail)
	dc.OnError(func(error) { l.fail() })
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateFailed || s == webrtc.PeerConnectionStateClosed {
			l.fail()
		}
	})
	dc.OnMessage(func(d webrtc.DataChannelMessage) {
		var m message
		// A zero prefix distinguishes song bytes from JSON control messages.
		if len(d.Data) > 5 && len(d.Data) <= 8192 && d.Data[0] == 0 {
			m = message{Kind: "chunk", Seq: binary.BigEndian.Uint32(d.Data[1:5]), data: d.Data[5:]}
		} else if len(d.Data) > 8192 || json.Unmarshal(d.Data, &m) != nil {
			l.fail()
			return
		}
		select {
		case l.incoming <- m:
		default:
			l.fail()
		}
	})
	// Start a single deadline as soon as the code is authenticated, covering
	// gathering, the SDP exchange, connectivity checks and the data channel.
	var deadline time.Time
	var direct <-chan time.Time
	status := func(text string) { report(text, deadline) }
	startDirect := func() {
		limit := n.directLimit
		if limit == 0 {
			limit = 20 * time.Second
		}
		deadline = time.Now().Add(limit)
		direct = time.After(limit)
		status("Finding network addresses")
	}
	failure := errGather
	// Wait for complete ICE gathering so each side sends just one SDP.
	local := func(desc webrtc.SessionDescription, err error) (string, error) {
		if err != nil {
			return "", err
		}
		done := webrtc.GatheringCompletePromise(pc)
		if err := pc.SetLocalDescription(desc); err != nil {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-direct:
			return "", errGather
		case <-done:
		}
		return pc.LocalDescription().SDP, nil
	}
	var outgoing intro
	// One password attempt per invitation. Repeat the same proof on loss,
	// never run a second exchange for the same host code.
	var initiator *cpace.Initiator
	var responder *cpace.Responder
	var peer string
	want := "hello"
	if !host {
		var nonce [16]byte
		rand.Read(nonce[:])
		outgoing = intro{Role: "hello", Session: hex.EncodeToString(nonce[:])}
		initiator, outgoing.Proof, err = cpace.NewInitiator(key.config(code, outgoing.Session))
		if err != nil {
			return nil, err
		}
		want = "reply"
	}
	// Ephemeral events have no backlog. Repeat until both sides are direct.
	publish := func() error {
		if outgoing.Role == "" {
			return nil
		}
		b, err := key.publish(outgoing)
		if err == nil {
			r.broadcast(b)
		}
		return err
	}
	if err := publish(); err != nil {
		return nil, err
	}
	repeat := time.NewTicker(7 * time.Second)
	defer repeat.Stop()
	var checking <-chan time.Time
	if !host {
		checking = time.After(40 * time.Second)
	}
	joined := false
	for {
		select {
		case <-reachable:
			failure = errSecure
			status("Securing the connection")
		case <-ready:
			l.match = key.match
			success = true
			return l, nil
		case <-r.joined:
			if !joined && direct == nil {
				if host {
					status("Waiting for your friend")
				} else {
					status("Looking for the host")
				}
			}
			joined = true
		case <-ctx.Done():
			if !joined {
				return nil, errors.New("Check Wi-Fi and the Q2 clock")
			}
			return nil, errors.New("Room timed out. Try a new code")
		case <-l.lost:
			if direct != nil {
				return nil, failure
			}
			return nil, errLink
		case <-checking:
			return nil, errors.New("Check the code or create a new room")
		case <-direct:
			return nil, failure
		case <-repeat.C:
			if !joined {
				status("Check Wi-Fi and the Q2 clock")
			}
			if err := publish(); err != nil {
				return nil, err
			}
		case data := <-r.in:
			if want == "" {
				continue
			}
			v, ok := key.read(data, want)
			if !ok || (want != "hello" && v.Session != outgoing.Session) || (peer != "" && v.author != peer) {
				continue
			}
			switch want {
			case "hello":
				var reply []byte
				responder, reply, err = cpace.NewResponder(key.config(code, v.Session), v.Proof)
				if err != nil {
					continue
				}
				status("Checking the code")
				peer = v.author
				outgoing = intro{Role: "reply", Session: v.Session, Proof: reply}
				want = "offer"
				checking = time.After(35 * time.Second)
				if err := publish(); err != nil {
					return nil, err
				}
				continue
			case "reply":
				confirm, result, err := initiator.Finish(v.Proof)
				if err != nil || key.unlock(result, v.author) != nil {
					return nil, errCode
				}
				checking = nil
				startDirect()
				peer = v.author
				sdp, err := local(pc.CreateOffer(nil))
				if err != nil {
					return nil, err
				}
				failure = errAnswer
				status("Waiting for host response")
				outgoing = key.seal("offer", v.Session, sdp, confirm)
				want = "answer"
				if err := publish(); err != nil {
					return nil, err
				}
				continue
			case "offer":
				result, err := responder.Finish(v.Proof)
				if err != nil || key.unlock(result, v.author) != nil {
					return nil, errCode
				}
			}
			checking = nil
			remote, err := key.open(v)
			if err != nil {
				return nil, err
			}
			if host {
				startDirect()
			}
			typ := webrtc.SDPTypeAnswer
			if host {
				typ = webrtc.SDPTypeOffer
			}
			if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: typ, SDP: remote}); err != nil {
				return nil, err
			}
			if host {
				sdp, err := local(pc.CreateAnswer(nil))
				if err != nil {
					return nil, err
				}
				outgoing = key.seal("answer", v.Session, sdp, nil)
				if err := publish(); err != nil {
					return nil, err
				}
			}
			want = ""
			failure = errDirect
			if !publicCandidate(remote) && !publicCandidate(pc.LocalDescription().SDP) {
				failure = errAddress
			}
			status("Testing the direct link")
		}
	}
}
