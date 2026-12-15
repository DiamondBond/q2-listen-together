// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"fmt"
	"strings"
	"testing"
)

func pickerRow(t *testing.T, d *device, op, arg, title string) row {
	t.Helper()
	var result row
	waitFor(t, title, func() bool {
		for _, item := range d.ask(op, arg).Rows {
			if item.Title == title {
				result = item
				return true
			}
		}
		return false
	})
	return result
}

func TestSearchAndSend(t *testing.T) {
	n, relay := testNetwork(t)
	host, guest := connectNetworks(t, n, n, relay)
	waitFor(t, "connected", func() bool { return host.has("Connected") && guest.has("Connected") })
	const file = "Fjord/Live/Sea Glass.flac"
	const other = "Fjord/Studio/Sea Glass.flac"
	host.add(t, file, "live recording")
	host.add(t, other, "studio recording")
	host.add(t, ".private/Sea Glass.flac", "hidden")
	host.add(t, "Fjord/Live/Sea Glass.m3u", "playlist")
	guest.add(t, "Renamed/song.flac", "studio recording")

	if !host.has("Search songs") || !host.has("Choose song") || guest.has("Search songs") || guest.has("Choose song") {
		t.Fatal(host.ask("menu"), guest.ask("menu"))
	}
	const query = "gLaSs   FJORD live"
	song := pickerRow(t, host, "search", query, "Sea Glass.flac")
	if song.URI != "choose" || song.Subtitle != "Fjord/Live" || strings.Contains(song.Context, "Fjord") {
		t.Fatal(song)
	}
	if guest.ask("search", query).Rows[0].Title != "Host only" || guest.ask("browse", ".").Rows[0].Title != "Host only" || guest.ask("choose", song.Context).Message == "" {
		t.Fatal("guest could pick a song")
	}
	if host.ask("choose", file).Message == "" || host.ask("choose", "../file.flac").Message == "" {
		t.Fatal("accepted a path instead of a local choice")
	}
	host.ask(song.URI, song.Context)
	send := pickerRow(t, host, "search", query, "Send song")
	if guest.has("Sea Glass") || guest.has("Fjord") || len(host.loaded())+len(guest.loaded()) != 0 {
		t.Fatal("sent or played before approval")
	}
	host.ask(send.URI, send.Context)
	accept := button(t, guest, "accept")
	guest.ask(accept.URI, accept.Context)
	waitFor(t, "started from search", func() bool { return host.has("Listening together") && guest.has("Listening together") })
	if host.read().path != file || guest.read().path != inbox+"/Sea Glass.flac" || !host.has("Choose song") {
		t.Fatal(host.read(), guest.read())
	}

	// Change songs directly from the room. The other version is present
	// under a different name and should never need a transfer.
	artist := pickerRow(t, host, "browse", ".", "Fjord")
	album := pickerRow(t, host, artist.URI, artist.Context, "Studio")
	track := pickerRow(t, host, album.URI, album.Context, "Sea Glass.flac")
	host.ask(track.URI, track.Context)
	waitFor(t, "switched to matching copy", func() bool { return host.read().path == other && guest.read().path == "Renamed/song.flac" })
	if host.has("Send song") || guest.has("Save and play") || !host.has("Compare cards") {
		t.Fatal("picker required a comparison or transfer")
	}
}

func TestPickerPages(t *testing.T) {
	p := picker{key: "room:"}
	for i := range 101 {
		p.names = append(p.names, fmt.Sprintf("夜/Album/%03d.flac", i))
		if len(p.page("browse", ".", "", "").Rows) != 3 {
			t.Fatal("duplicated a folder during scanning")
		}
	}
	p.done = true
	for _, tc := range []struct{ op, arg string }{{"search", "FLAC   夜"}, {"browse", "夜/Album/"}} {
		seen := 0
		for cursor := ""; ; {
			page := p.page(tc.op, tc.arg, cursor, "")
			_, kept := page.Encode("1")
			if kept != len(page.Rows) || page.Rows[0].Kind != "search" {
				t.Fatal("truncated page or missing keyboard")
			}
			for _, item := range page.Rows[2:] {
				if item.URI != "choose" || p.resolve(item.Context) != p.names[seen] {
					t.Fatal(item)
				}
				seen++
			}
			if page.Cursor == "" {
				break
			}
			cursor = page.Cursor
		}
		if seen != len(p.names) {
			t.Fatal("missing songs", seen)
		}
	}
	if p.page("search", "missing", "", "").Rows[1].Title != "No songs found" {
		t.Fatal("missing empty result")
	}
	for _, key := range []string{"previous:0", "room:-1", "room:101", "room:foo", "room:999999999999999999999999"} {
		if p.resolve(key) != "" {
			t.Fatal(key)
		}
	}
}
