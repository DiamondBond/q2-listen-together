// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DiamondBond/q2-listen-together/internal/q2spot"
)

// A tiny stand-in for the firmware, with its real request, acknowledgement,
// state and playlist files. Do not use a mock of the WebRTC data channel.
type device struct {
	*app
	dir   string
	mu    sync.Mutex
	loads []time.Time
}

func newDevice(t *testing.T, n network) *device {
	ctx, cancel := context.WithCancel(context.Background())
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".listen-together"), 0755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	d := &device{app: &app{ctx: ctx, net: n, root: root, player: player{t.TempDir()}}, dir: dir}
	if err := write(filepath.Join(d.tmp, "q2-addon.caps"), "player field\n"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); d.firmware(ctx) }()
	t.Cleanup(func() { cancel(); d.running.Wait(); <-done; root.Close() })
	return d
}
func (d *device) add(t *testing.T, name, data string) {
	p := filepath.Join(d.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}
func (d *device) set(s playback) {
	write(filepath.Join(d.tmp, "q2-player"), fmt.Sprintf("owner=player\npath=%s%s\nstatus=%s\nsec=%d\ncuestart=0\ncueend=0\n", cardPrefix, s.path, s.status, s.sec))
}
func (d *device) loaded() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Time{}, d.loads...)
}

func (d *device) firmware(ctx context.Context) {
	last := ""
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		b, _ := os.ReadFile(d.file(".player"))
		seq, cmd, ok := strings.Cut(strings.TrimSpace(string(b)), "\n")
		if !ok || seq == last {
			continue
		}
		last = seq
		s := d.read()
		for _, line := range strings.Split(cmd, "\n") {
			switch line {
			case "load 0":
				list, _ := os.ReadFile(d.file(".list"))
				name := strings.TrimPrefix(strings.TrimSpace(string(list)), cardPrefix)
				if _, err := inspect(d.root, name); err != nil {
					panic("not a song: " + name)
				}
				s = playback{name, "playing", 0}
				d.mu.Lock()
				d.loads = append(d.loads, time.Now())
				d.mu.Unlock()
			case "toggle":
				if s.status == "playing" {
					s.status = "paused"
				} else {
					s.status = "playing"
				}
			case "pause":
				s.status = "paused"
			case "play":
				s.status = "playing"
			default:
				if !strings.HasPrefix(line, "seek ") {
					panic(line)
				}
				ms, _ := strconv.Atoi(line[5:])
				s.sec = ms / 1000
			}
		}
		d.set(s)
		write(d.file(".player.done"), seq+" ok\n")
	}
}
func (d *device) ask(op string, args ...string) reply {
	return d.device(q2spot.Request{ID: "1", Op: op, Args: args})
}
func (d *device) has(text string) bool { return strings.Contains(fmt.Sprint(d.ask("menu")), text) }

func TestTwoQ2s(t *testing.T) {
	n, relay := testNetwork(t)
	host, guest := newDevice(t, n), newDevice(t, n)
	host.add(t, "A/unique.flac", "abc")
	guest.add(t, "A/unique.flac", "def")
	host.add(t, "A/song #1.flac", "the same bytes")
	guest.add(t, "另一个地方/Track 2.mp3", "the same bytes")
	guest.add(t, "Z/duplicate.flac", "the same bytes")
	host.set(playback{"A/unique.flac", "paused", 9})
	host.ask("host")
	code := host.ask("menu").Rows[0].Title
	if parseCode(code) == "" {
		t.Fatal(code)
	}
	waitFor(t, "host subscribed", func() bool { active, bad, _ := relay.counts(); return active == 1 && bad >= 4 })
	if !strings.Contains(fmt.Sprint(guest.ask("join", strings.ToLower(code))), "Joining room") {
		t.Fatal("missing field reply")
	}
	waitFor(t, "WebRTC", func() bool { return host.has("Connected") && guest.has("Connected") })
	waitFor(t, "relay shutdown", func() bool { active, _, _ := relay.counts(); return active == 0 })
	_, bad, events := relay.counts()
	if bad < 8 || events < 2 {
		t.Fatal("did not try five relays each", bad, events)
	}
	host.ask("current")
	waitFor(t, "mismatch", func() bool { return host.has("No identical copy") && guest.has("No identical copy") })
	if len(host.loaded())+len(guest.loaded()) != 0 {
		t.Fatal("played non-matching files")
	}
	host.ask("compare")
	waitFor(t, "compare opt-in", func() bool { return guest.has("Accept card comparison") })
	guest.ask("compare")
	waitFor(t, "one shared song", func() bool { return host.has("Shared songs (1)") && guest.has("Shared songs (1)") })
	rows := host.ask("shared").Rows
	if len(rows) != 2 || rows[1].Title != "song #1.flac" || rows[1].Kind != "action" || !validID(rows[1].Context) {
		t.Fatal(rows)
	}
	if guest.ask("shared").Rows[1].Kind != "info" {
		t.Fatal("guest can choose tracks")
	}
	waitFor(t, "comparison complete", func() bool { return host.has("Compared both cards") && guest.has("Compared both cards") })
	host.ask(rows[1].URI, rows[1].Context)
	waitFor(t, "start", func() bool { return host.has("Listening together") && guest.has("Listening together") })
	a, b := host.loaded(), guest.loaded()
	if len(a) != 1 || len(b) != 1 {
		t.Fatal(a, b)
	}
	delta := a[0].Sub(b[0]).Abs()
	t.Log("simulated player load skew", delta)
	if delta > 150*time.Millisecond {
		t.Fatal("starts too far apart")
	}
	if guest.read().path == host.read().path {
		t.Fatal("did not resolve local paths")
	}
	host.ask("toggle")
	waitFor(t, "pause from room", func() bool { return guest.read().status == "paused" })
	host.set(playback{"A/song #1.flac", "paused", 46})
	waitFor(t, "pause and seek", func() bool { return guest.read().status == "paused" && guest.read().sec == 46 })
	host.set(playback{"A/song #1.flac", "playing", 49})
	waitFor(t, "resume and seek", func() bool { return guest.read().status == "playing" && guest.read().sec == 49 })
	// Reselect after the guest's matching copies were changed.
	guest.add(t, "另一个地方/Track 2.mp3", "different data")
	guest.add(t, "Z/duplicate.flac", "different data")
	host.ask("pick", rows[1].Context)
	waitFor(t, "stale match refused", func() bool { return host.has("No identical copy") })
	if len(host.loaded())+len(guest.loaded()) != 2 {
		t.Fatal("trusted cached hash")
	}
	host.ask("leave")
	waitFor(t, "both left", func() bool { return host.has("Create room") && guest.has("Create room") })
	_, _, after := relay.counts()
	if events != after {
		t.Fatal("relay used after pairing")
	}
	relay.mu.Lock()
	defer relay.mu.Unlock()
	for _, private := range []string{"candidate:", "fingerprint:", parseCode(code), "unique.flac", "the same bytes", rows[1].Context} {
		if strings.Contains(relay.traffic.String(), private) {
			t.Fatal("private data reached relay", private)
		}
	}
}

func TestFollow(t *testing.T) {
	for _, tc := range []struct {
		cur     string
		sec     int
		playing bool
		want    string
	}{
		{"playing", 9, true, ""}, {"playing", 11, true, ""}, {"playing", 15, true, "seek 15000"},
		{"playing", 9, false, "pause\nseek 9000"}, {"paused", 10, true, "play"},
		{"paused", 4, true, "seek 4000\nplay"}, {"paused", 10, false, ""},
	} {
		if got := follow(playback{"song", tc.cur, 10}, tc.playing, tc.sec); got != tc.want {
			t.Errorf("%+v got %q", tc, got)
		}
	}
}
