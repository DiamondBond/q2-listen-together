// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMovedCache(t *testing.T) {
	d := newDevice(t, network{})
	t.Setenv("Q2_APP_DIR", "/mnt/mmc/.q2/apps/listen-together")
	if err := os.MkdirAll(filepath.Join(d.dir, ".q2/apps/listen-together"), 0755); err != nil {
		t.Fatal(err)
	}
	s := song{"track.mp3", 10, 42}
	id := strings.Repeat("a", 64)
	saveCache(t.Context(), d.root, []song{s}, map[song]string{s: id})
	if readCache(d.root)[s] != id || cachePath() != ".q2/apps/listen-together/hashes.tsv" {
		t.Fatal("relocated cache missing")
	}
}

func TestCacheAndCardBoundary(t *testing.T) {
	d := newDevice(t, network{})
	for _, name := range []string{"../foo.mp3", "/mnt/mmc/song.wav", "a/../../song.flac", "a\nb.mp3", "x/.hidden/track.mp3", "x.m3u", ".app/secret.flac"} {
		if audio(name) {
			t.Fatalf("accepted %q", name)
		}
	}
	d.add(t, "Music/01.FLAC", "identical")
	d.add(t, "Music/02.wav", "a different size")
	d.add(t, "Music/03.txt", "identical")
	d.add(t, ".app/private.flac", "identical")
	if err := os.Symlink("Music/01.FLAC", filepath.Join(d.dir, "link.flac")); err != nil {
		t.Fatal(err)
	}
	s, err := inspect(d.root, "Music/01.FLAC")
	if err != nil {
		t.Fatal(err)
	}
	var k secret
	peer := make(chan map[string]bool, 1)
	peer <- map[string]bool{k.sizeID(s): true}
	out := make(chan batch, 16)
	compare(t.Context(), d.root, k, peer, out)
	close(out)
	var sizes, ids []string
	for b := range out {
		switch b.msg.Kind {
		case "sizes":
			sizes = append(sizes, b.msg.IDs...)
		case "hashes":
			ids = append(ids, b.msg.IDs...)
		}
	}
	digest := sha256.Sum256([]byte("identical"))
	h := hex.EncodeToString(digest[:])
	if len(sizes) != 2 || len(ids) != 1 || ids[0] != k.token("song", h) {
		t.Fatal(sizes, ids)
	}
	cache := readCache(d.root)
	if len(cache) != 1 || cache[s] != h {
		t.Fatal(cache)
	}
	other := secret{1}
	if k.token("song", h) == other.token("song", h) {
		t.Fatal("token reused across rooms")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := digestFile(ctx, d.root, s); err == nil {
		t.Fatal("read after cancellation")
	}
}

func TestSharedPages(t *testing.T) {
	s := session{host: true}
	for i := range 101 {
		s.shared = append(s.shared, choice{fmt.Sprintf("%064x", i), fmt.Sprintf("folder/%d.mp3", i)})
	}
	seen := 0
	for cursor := ""; ; {
		page := s.songs(cursor)
		if len(page.Rows) > 50 {
			t.Fatal("too many rows")
		}
		for _, item := range page.Rows[1:] {
			if item.Context != fmt.Sprintf("%064x", seen) {
				t.Fatalf("bad row %d: %v", seen, item)
			}
			seen++
		}
		cursor = page.Cursor
		if cursor == "" {
			break
		}
	}
	if seen != 101 {
		t.Fatal("incomplete list", seen)
	}
}

func TestMatchingManyBatches(t *testing.T) {
	n, r := testNetwork(t)
	host, guest := newDevice(t, n), newDevice(t, n)
	const count = 8*batchSize + 1
	for j := range count {
		data := fmt.Sprintf("%04d", j)
		host.add(t, "Album/"+data+".mp3", data)
		guest.add(t, "Songs/Disc1/"+data+".mp3", data)
	}
	host.ask("host")
	waitFor(t, "subscription", func() bool { active, _, _ := r.counts(); return active == 1 })
	guest.ask("join", host.ask("menu").Rows[0].Title)
	waitFor(t, "pair", func() bool { return host.has("Connected") && guest.has("Connected") })
	host.ask("compare")
	guest.ask("compare")
	waitFor(t, "full lists", func() bool { return host.has("Compared both cards") && guest.has("Compared both cards") })
	for _, d := range []*device{host, guest} {
		if !d.has(fmt.Sprintf("Shared songs (%d)", count)) {
			t.Fatal(d.ask("menu"))
		}
		if len(readCache(d.root)) != count {
			t.Fatal("did not cache the full scan")
		}
	}
}

func TestOneSongWithoutScan(t *testing.T) {
	n, r := testNetwork(t)
	host, guest := newDevice(t, n), newDevice(t, n)
	host.add(t, "Song.flac", "recording")
	guest.add(t, "Other/01.flac", "recording")
	host.set(playback{"Song.flac", "paused", 1})
	host.ask("host")
	waitFor(t, "subscription", func() bool { active, _, _ := r.counts(); return active == 1 })
	guest.ask("join", host.ask("menu").Rows[0].Title)
	waitFor(t, "pair", func() bool { return host.has("Connected") && guest.has("Connected") })
	host.ask("current")
	waitFor(t, "same track", func() bool { return host.has("Listening together") && guest.has("Listening together") })
	if len(readCache(guest.root)) != 0 || !strings.HasPrefix(guest.read().path, "Other/") {
		t.Fatal(guest.read())
	}
	guest.ask("leave")
	waitFor(t, "pause on exit", func() bool { return host.read().status == "paused" && guest.read().status == "paused" })
}
