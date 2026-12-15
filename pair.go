// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

type network struct {
	relays   []string
	stun     []string
	loopback bool
}

var internet = network{
	relays: []string{"wss://relay.damus.io", "wss://nos.lol", "wss://relay.primal.net", "wss://relay.snort.social", "wss://nostr.mom"},
	stun:   []string{"stun:stun.cloudflare.com:3478", "stun:stun.l.google.com:19302"},
}

var errLink = errors.New("Connection lost")

type link struct {
	pc       *webrtc.PeerConnection
	dc       *webrtc.DataChannel
	match    secret
	incoming chan message
	lost     chan struct{}
}

func (l *link) send(m message) error {
	b, err := json.Marshal(m)
	if err != nil || len(b) > 8192 || l.dc.BufferedAmount() > 512<<10 || l.dc.Send(b) != nil {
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

func (n network) pair(parent context.Context, host bool, code string, status func(string)) (*link, error) {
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
	settings.SetSTUNGatherTimeout(4 * time.Second)
	settings.SetIncludeLoopbackCandidate(n.loopback)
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
	l := &link{pc: pc, dc: dc, match: key.match, incoming: make(chan message, 96), lost: make(chan struct{}, 1)}
	ready := make(chan struct{})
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
		if len(d.Data) > 8192 || json.Unmarshal(d.Data, &m) != nil {
			l.fail()
			return
		}
		select {
		case l.incoming <- m:
		default:
			l.fail()
		}
	})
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
		case <-done:
		}
		return pc.LocalDescription().SDP, nil
	}
	var outgoing intro
	want := "offer"
	if !host {
		want = "answer"
		var nonce [16]byte
		rand.Read(nonce[:])
		sdp, err := local(pc.CreateOffer(nil))
		if err != nil {
			return nil, err
		}
		outgoing = intro{"offer", hex.EncodeToString(nonce[:]), sdp}
	}
	// Ephemeral events have no backlog. Repeat until both sides are direct.
	publish := func() error {
		if outgoing.SDP == "" {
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
	var direct <-chan time.Time
	joined := false
	for {
		select {
		case <-ready:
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
			return nil, errLink
		case <-direct:
			return nil, errors.New("No direct link. Try another network")
		case <-repeat.C:
			if !joined {
				status("Check Wi-Fi and the Q2 clock")
			}
			if err := publish(); err != nil {
				return nil, err
			}
		case data := <-r.in:
			if direct != nil {
				continue
			}
			v, ok := key.read(data, want)
			if !ok || (!host && v.Session != outgoing.Session) {
				continue
			}
			status("Connecting directly")
			typ := webrtc.SDPTypeAnswer
			if host {
				typ = webrtc.SDPTypeOffer
			}
			if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: typ, SDP: v.SDP}); err != nil {
				return nil, err
			}
			if host {
				sdp, err := local(pc.CreateAnswer(nil))
				if err != nil {
					return nil, err
				}
				outgoing = intro{"answer", v.Session, sdp}
				if err := publish(); err != nil {
					return nil, err
				}
			}
			direct = time.After(30 * time.Second)
		}
	}
}
