// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pion/transport/v5/vnet"
)

func button(t *testing.T, d *device, op string) row {
	t.Helper()
	var item row
	waitFor(t, op+" button", func() bool {
		for _, b := range d.ask("menu").Rows {
			if b.URI == op && b.Context != "" {
				item = b
				return true
			}
		}
		return false
	})
	return item
}

func TestSendSong(t *testing.T) {
	h, g, relay := separateNetworks(t, vnet.EndpointIndependent)
	host, guest := connectNetworks(t, h, g, relay)
	waitFor(t, "connected", func() bool { return host.has("Connected") && guest.has("Connected") })
	_, _, events := relay.counts()
	const src = "Private Album/01 – 海.flac"
	const dst = inbox + "/01 – 海.flac"
	const saved = inbox + "/01 – 海 (2).flac"
	data := strings.Repeat("a\x00b\ncDEFGH", 64000) + "last packet"
	host.add(t, src, data)
	host.set(playback{src, "paused", 0})
	guest.add(t, dst, "keep this copy")
	offer := func() row {
		host.ask("current")
		send := button(t, host, "send")
		if guest.has("海.flac") || guest.has("Save and play") {
			t.Fatal("filename sent without host approval")
		}
		host.ask(send.URI, send.Context)
		accept := button(t, guest, "accept")
		if guest.has("Private Album") || !guest.has("海.flac") || !guest.has("626 KiB") {
			t.Fatal(guest.ask("menu"))
		}
		return accept
	}
	old := offer()
	decline := button(t, guest, "cancel")
	guest.ask(decline.URI, decline.Context)
	waitFor(t, "declined", func() bool { return host.has("Transfer cancelled") })
	accept := offer()
	if guest.ask(old.URI, old.Context).Message != "Offer changed" {
		t.Fatal("accepted a stale prompt")
	}
	files, err := os.ReadDir(filepath.Join(guest.dir, inbox))
	if err != nil || len(files) != 1 || len(host.loaded())+len(guest.loaded()) != 0 {
		t.Fatal("transferred before acceptance", files, err)
	}
	guest.ask(accept.URI, accept.Context)
	waitFor(t, "shared playback", func() bool { return guest.has("Listening together") && host.has("Listening together") })
	if guest.read().path != saved || host.read().path != src {
		t.Fatal(host.ask("menu"), guest.ask("menu"))
	}
	for name, want := range map[string]string{dst: "keep this copy", saved: data} {
		if b, err := guest.root.ReadFile(name); err != nil || !bytes.Equal(b, []byte(want)) {
			t.Fatal(name, len(b), err)
		}
	}
	if _, _, after := relay.counts(); after != events {
		t.Fatal("relays used after pairing")
	}
	// The saved file participates in later comparisons, without duplicates.
	host.ask("compare")
	guest.ask("compare")
	waitFor(t, "finished scan", func() bool { return host.has("Compared both cards") && guest.has("Compared both cards") })
	if !guest.has("Shared songs (1)") || !host.has("Shared songs (1)") {
		t.Fatal(host.ask("menu"), guest.ask("menu"))
	}
}

func TestTransferFailure(t *testing.T) {
	n, relay := testNetwork(t)
	host, guest := connectNetworks(t, n, n, relay)
	waitFor(t, "connected", func() bool { return host.has("Connected") && guest.has("Connected") })
	const name = "song.wav"
	host.set(playback{name, "paused", 0})
	offer := func() row {
		host.ask("current")
		send := button(t, host, "send")
		host.ask(send.URI, send.Context)
		return button(t, guest, "accept")
	}
	check := func() {
		files, err := os.ReadDir(filepath.Join(guest.dir, inbox))
		if err != nil || len(files) != 0 || len(guest.loaded())+len(host.loaded()) != 0 {
			t.Fatal("saved or played an incomplete song", files, err)
		}
	}
	// An edit that keeps the size and timestamp still has to match the
	// original digest, even if the host's metadata check can't detect it.
	host.add(t, name, "old")
	st, err := host.root.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	accept := offer()
	host.add(t, name, "new")
	if err := host.root.Chtimes(name, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	guest.ask(accept.URI, accept.Context)
	waitFor(t, "rejected changed bytes", func() bool { return guest.has("Song did not match") && host.has("Transfer cancelled") })
	check()
	// Disconnect with bytes on the receiving card.
	if err := os.Truncate(filepath.Join(host.dir, name), 8<<20); err != nil {
		t.Fatal(err)
	}
	accept = offer()
	guest.ask(accept.URI, accept.Context)
	waitFor(t, "first batch", func() bool { return guest.has("Receiving ·") })
	host.ask("leave")
	waitFor(t, "closed", func() bool { return guest.has("Create room") })
	check()
}

func TestTransferBoundaries(t *testing.T) {
	for _, name := range []string{"../x.flac", "foo/x.mp3", "foo\\x.mp3", ".hidden.mp3", "x\nload 0.flac", "x\u202eflac.mp3", "x.exe", "x.m3u", "x:stream.flac", strings.Repeat("a", 241) + ".mp3"} {
		if validName(name) {
			t.Error(name)
		}
	}
	d := newDevice(t, network{})
	r := &room{session: &session{}, root: d.root}
	if err := r.openDownload(); err != nil {
		t.Fatal(err)
	}
	part := r.xfer.part
	r.xfer.file.WriteString("unfinished")
	r.reset()
	if _, err := d.root.Lstat(part); !os.IsNotExist(err) {
		t.Fatal("partial file left after reset", err)
	}
	if err := d.root.Remove(inbox); err != nil {
		t.Fatal(err)
	}
	if err := d.root.Symlink("../.listen-together", inbox); err != nil {
		t.Fatal(err)
	}
	if err := r.openDownload(); err == nil {
		t.Fatal("followed symlink")
	}
}
