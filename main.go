// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/DiamondBond/q2-listen-together/internal/q2spot"
)

type app struct {
	player
	net     network
	root    *os.Root
	ctx     context.Context
	mu      sync.Mutex
	current *session
	notice  string
	last    time.Time
	running sync.WaitGroup
}

func (a *app) begin(host bool, code string) {
	ctx, cancel := context.WithCancel(a.ctx)
	s := &session{host: host, action: make(chan string, 1), cancel: cancel, status: "Contacting relays"}
	if host {
		s.code = code
	}
	a.current = s
	a.notice = ""
	a.running.Go(func() {
		defer cancel()
		write(a.file(".state"), "hold=1\nwifi_hold=1\n")
		l, err := a.net.pair(ctx, host, code, s.note)
		if err == nil {
			err = s.run(ctx, a.player, a.root, l)
			l.pc.Close()
		}
		os.Remove(a.file(".state"))
		a.mu.Lock()
		defer a.mu.Unlock()
		a.last = time.Now()
		a.current = nil
		if err != nil && ctx.Err() == nil {
			a.notice = err.Error()
		}
	})
}

type row = q2spot.Row
type reply = q2spot.Reply

func info(title, detail string) row { return row{Kind: "info", Title: title, Subtitle: detail} }
func action(op, title, detail string) row {
	return row{Kind: "action", URI: op, Title: title, Subtitle: detail}
}
func live(rows ...row) reply { return reply{Message: "refresh", Rows: rows} }

func (a *app) device(req q2spot.Request) reply {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil {
		return q2spot.Fail(q2spot.Unavailable, "Closing")
	}
	a.last = time.Now()
	caps, _ := os.ReadFile(filepath.Join(a.tmp, "q2-addon.caps"))
	if !slices.Contains(strings.Fields(string(caps)), "player") || !slices.Contains(strings.Fields(string(caps)), "field") {
		return live(info("Update Q2 Pod", "Player and text entry support needed"))
	}
	s := a.current
	switch req.Op {
	case "host":
		if s == nil {
			a.begin(true, invite())
		}
		return reply{}
	case "join":
		if s == nil {
			if code := parseCode(req.Arg(0)); code != "" {
				a.begin(false, code)
			} else {
				a.notice = "Enter all 20 digits"
			}
		}
		s = a.current // A field submission expects the entire next page.
	case "leave":
		if s != nil {
			s.cancel()
		}
		return reply{Message: "Leaving room"}
	case "compare", "current", "pick", "toggle":
		if s == nil {
			return reply{Message: "Room closed"}
		}
		op := req.Op
		if op == "pick" {
			op = req.Arg(0)
			if !validID(op) {
				return reply{Message: "Select the song again"}
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.connected {
			return reply{Message: "Still connecting"}
		}
		if op != "compare" && (!s.host || s.busy) {
			return reply{Message: "Wait for the song check"}
		}
		select {
		case s.action <- op:
			return reply{}
		default:
			return reply{Message: "Please wait"}
		}
	case "shared":
		if s == nil {
			return live(info("Room closed", "Press Return"))
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.songs(req.Arg(0))
	case "menu":
	default:
		return q2spot.Fail(q2spot.Unsupported, "Unknown action")
	}
	if s == nil {
		rows := []row{action("host", "Create room", "Share a private code with one friend"),
			{Kind: "field", URI: "join", Title: "Join with code", Subtitle: "Let the host start matching songs"},
			info("Before you join", "Shared playback replaces your queue")}
		if a.notice != "" {
			rows = append([]row{info("Listen Together", a.notice)}, rows...)
		}
		return live(rows...)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.menu()
}

func (s *session) menu() reply {
	if !s.connected {
		label := "Joining room"
		if s.code != "" {
			c := s.code
			label = strings.Join([]string{c[:4], c[4:8], c[8:12], c[12:16], c[16:]}, " ")
		}
		return live(info(label, s.status), info("Code expires in 3 minutes", "Keep it between the two of you"), action("leave", "Cancel", ""))
	}
	role := "Connected · Guest"
	if s.host {
		role = "Connected · Host"
	}
	if s.playing {
		role = "Listening together"
	}
	rows := []row{info(role, s.status)}
	if s.host && s.playing {
		rows = append(rows, action("toggle", "Play / Pause", "Control both players"))
	} else if s.host && !s.busy {
		rows = append(rows, action("current", "Play current song", "Start from the beginning on both Q2s"))
	}
	if !s.opted {
		label := "Compare cards"
		if s.requested {
			label = "Accept card comparison"
		}
		rows = append(rows, action("compare", label, "Compare music by size and file hash"))
	} else {
		rows = append(rows, row{Kind: "list", URI: "shared", Title: fmt.Sprintf("Shared songs (%d)", len(s.shared)), Subtitle: s.progress})
	}
	return live(append(rows, action("leave", "Leave room", ""))...)
}

func (s *session) songs(cursor string) reply {
	if len(s.shared) == 0 {
		return live(info("No shared songs yet", s.progress))
	}
	offset, _ := strconv.Atoi(cursor)
	if offset < 0 || offset >= len(s.shared) {
		offset = 0
	}
	page := live(info(s.status, s.progress))
	end := min(offset+45, len(s.shared))
	for _, song := range s.shared[offset:end] {
		item := info(path.Base(song.name), path.Dir(song.name))
		if item.Subtitle == "." {
			item.Subtitle = "Card"
		}
		if s.host {
			item.Kind, item.URI, item.Context = "action", "pick", song.id
		}
		page.Rows = append(page.Rows, item)
	}
	if end < len(s.shared) {
		page.Cursor = strconv.Itoa(end)
	}
	return page
}

func (a *app) serve() error {
	ctx, cancel := context.WithCancel(a.ctx)
	a.ctx = ctx
	defer func() {
		a.mu.Lock()
		cancel()
		a.mu.Unlock()
		a.running.Wait()
		for _, suffix := range []string{".browse.sock", ".state", ".player", ".list"} {
			os.Remove(a.file(suffix))
		}
	}()
	a.last = time.Now()
	for _, suffix := range []string{".state", ".player", ".list"} {
		os.Remove(a.file(suffix))
	}
	fail := make(chan error, 1)
	go func() { fail <- q2spot.Serve(a.file(".browse.sock"), a.device) }()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-fail:
			return err
		case now := <-t.C:
			a.mu.Lock()
			idle := a.current == nil && now.Sub(a.last) > 2*time.Minute
			a.mu.Unlock()
			if idle {
				return nil
			}
		}
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	root, err := os.OpenRoot(cardPrefix)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer root.Close()
	a := app{player: player{"/tmp"}, root: root, net: internet, ctx: ctx}
	if err = a.serve(); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
