// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5/vnet"
)

// Two separate routers and a STUN endpoint. Signalling still uses the
// local Nostr stub, but WebRTC must use public mappings to cross the WAN.
func separateNetworks(t *testing.T, mapping vnet.EndpointDependencyType) (network, network, *relay) {
	t.Helper()
	base, r := testNetwork(t)
	base.loopback = false
	base.stun = []string{"stun:192.0.2.1:3478"}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	log := logging.NewDefaultLoggerFactory()
	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "0.0.0.0/0", LoggerFactory: log})
	check(err)
	server, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.0.2.1"}})
	check(err)
	check(wan.AddNet(server))
	side := func(id int) network {
		lan, err := vnet.NewRouter(&vnet.RouterConfig{
			CIDR:          fmt.Sprintf("192.168.%d.0/24", id),
			StaticIPs:     []string{fmt.Sprintf("198.51.100.%d", id)},
			NATType:       &vnet.NATType{MappingBehavior: mapping, FilteringBehavior: vnet.EndpointAddrPortDependent},
			LoggerFactory: log,
		})
		check(err)
		nic, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{fmt.Sprintf("192.168.%d.5", id)}})
		check(err)
		check(lan.AddNet(nic))
		check(wan.AddRouter(lan))
		n := base
		n.transport = nic
		return n
	}
	left, right := side(1), side(2)
	check(wan.Start())
	t.Cleanup(func() { wan.Stop() })
	conn, err := server.ListenPacket("udp4", "192.0.2.1:3478")
	check(err)
	t.Cleanup(func() { conn.Close() })
	go func() {
		var buf [1500]byte
		for {
			n, addr, err := conn.ReadFrom(buf[:])
			if err != nil {
				return
			}
			src := addr.(*net.UDPAddr)
			var request stun.Message
			if stun.Decode(buf[:n], &request) != nil {
				continue
			}
			reply, err := stun.Build(&request, stun.BindingSuccess, &stun.XORMappedAddress{IP: src.IP, Port: src.Port})
			if err == nil {
				conn.WriteTo(reply.Raw, src)
			}
		}
	}()
	return left, right, r
}

func connectNetworks(t *testing.T, h, g network, r *relay) (*device, *device) {
	t.Helper()
	host, guest := newDevice(t, h), newDevice(t, g)
	host.ask("host")
	waitFor(t, "host subscription", func() bool { active, _, _ := r.counts(); return active == 1 })
	guest.ask("join", host.ask("menu").Rows[0].Title)
	return host, guest
}

func TestSeparateNetworks(t *testing.T) {
	h, g, r := separateNetworks(t, vnet.EndpointIndependent)
	// One STUN server is silent. The other public mapping still works.
	h.stun = append(h.stun, "stun:192.0.2.1:9999")
	host, guest := connectNetworks(t, h, g, r)
	waitFor(t, "gathering", func() bool { return host.has("Finding network addresses") && guest.has("Waiting for host response") })
	waitFor(t, "direct WAN link", func() bool { return host.has("Connected") && guest.has("Connected") })
	waitFor(t, "relay shutdown", func() bool { n, _, _ := r.counts(); return n == 0 })
	host.ask("compare")
	waitFor(t, "data over WAN", func() bool { return guest.has("Accept card comparison") })
}

func TestBlockedNetworks(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"incompatible mappings", errDirect},
		{"no public address", errAddress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, g, r := separateNetworks(t, vnet.EndpointAddrPortDependent)
			if tc.want == errAddress {
				h.stun = nil
				g.stun = nil
			}
			h.directLimit, g.directLimit = 2*time.Second, 2*time.Second
			host, guest := connectNetworks(t, h, g, r)
			waitFor(t, "checking link", func() bool { return host.has("Testing the direct link") && guest.has("s left") })
			waitFor(t, "connection failure on both screens", func() bool { return host.has(tc.want.Error()) && guest.has(tc.want.Error()) })
			for _, d := range []*device{host, guest} {
				if !d.has("Try another Wi-Fi") || !d.has("Create room") || len(d.loaded()) != 0 {
					t.Fatal(d.ask("menu"))
				}
				if _, err := os.Stat(d.file(".state")); !os.IsNotExist(err) {
					t.Fatal("still holding Wi-Fi")
				}
			}
			if n, _, _ := r.counts(); n != 0 {
				t.Fatal("relays left connected")
			}
		})
	}
}
