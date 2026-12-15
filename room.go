// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"context"
	"errors"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

// Only an explicit offer carries a basename. File chunks are binary and
// never decoded as commands. Paths and playback commands are always local.
type message struct {
	Kind    string
	data    []byte
	Copy    bool     `json:",omitempty"`
	Name    string   `json:",omitempty"`
	IDs     []string `json:",omitempty"`
	ID      string   `json:",omitempty"`
	Size    int64    `json:",omitempty"`
	Seq     uint32   `json:",omitempty"`
	At      int64    `json:",omitempty"`
	Echo    int64    `json:",omitempty"`
	Sec     int      `json:",omitempty"`
	Playing bool     `json:",omitempty"`
}

type choice struct{ id, name string }

// The firmware reads this view while the room loop owns the connection.
type session struct {
	host   bool
	action chan string
	cancel context.CancelFunc

	mu                                         sync.Mutex
	code, status, progress                     string
	connected, opted, requested, busy, playing bool
	shared                                     []choice
	linkBy                                     time.Time
	offer                                      fileOffer
	picker                                     picker
}

func (s *session) note(text string) {
	s.mu.Lock()
	s.status = text
	s.mu.Unlock()
}

type room struct {
	*session
	player
	*link
	root    *os.Root
	ctx     context.Context
	workers sync.WaitGroup

	// Comparison can run alongside playback and stops with the room.
	optedIn, peerIn, listed, done, peerDone bool
	sizes, remote                           map[string]bool
	local                                   map[string]song
	peerSizes                               chan map[string]bool
	batches                                 chan batch
	stopScan                                context.CancelFunc
	scanSummary                             string
	outstanding                             int

	origin                    time.Time
	pingAt, offset, roundTrip int64
	synced                    bool
	// One selection is in flight at a time. Seq excludes stale replies.
	xfer       transfer
	seq        uint32
	target     verified
	checked    chan verified
	abortCheck context.CancelFunc
	deadline   <-chan time.Time
	start      <-chan time.Time
	active     bool
	last       playback
	sent       time.Time
}

func (s *session) run(ctx context.Context, p player, root *os.Root, l *link) error {
	ctx, cancel := context.WithCancel(ctx)
	r := &room{session: s, player: p, link: l, ctx: ctx, root: root, origin: time.Now(),
		sizes: map[string]bool{}, remote: map[string]bool{}, local: map[string]song{},
		peerSizes: make(chan map[string]bool, 1), batches: make(chan batch, 4)}
	defer r.workers.Wait()
	defer cancel()
	s.mu.Lock()
	s.connected = true
	s.code = ""
	s.status = "Choose a song to play"
	if !s.host {
		s.status = "Your friend chooses the song"
	}
	s.mu.Unlock()
	return r.loop()
}

func (r *room) now() int64 { return time.Since(r.origin).Milliseconds() }

func (r *room) loop() error {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	lastPacket := time.Now()
	ping := time.Now().Add(2 * time.Second)
	if r.host {
		r.pingAt = r.now()
		if err := r.send(message{Kind: "ping", At: r.pingAt}); err != nil {
			return err
		}
	}
	defer func() {
		r.closeTransfer()
		if r.active {
			r.pauseLocal()
		}
	}()
	for {
		var err error
		// Bound queued comparison traffic on slow links. The control loop
		// stays responsive while waiting for the peer to consume a batch.
		batches := r.batches
		if r.outstanding >= 6 {
			batches = nil
		}
		select {
		case <-r.ctx.Done():
			r.send(message{Kind: "bye"})
			return nil
		case <-r.lost:
			return errLink
		case m := <-r.incoming:
			lastPacket = time.Now()
			err = r.receive(m)
		case act := <-r.action:
			switch act {
			case "toggle":
				if r.host && r.active && r.read().path == r.target.song.path {
					if e := r.command(r.ctx, "toggle"); e != nil {
						r.note(e.Error())
					}
				}
			case "index":
				r.beginPicker()
			case "compare":
				if !r.optedIn {
					r.optedIn = true
					r.mu.Lock()
					r.opted = true
					r.progress = "Waiting for your friend to compare"
					r.mu.Unlock()
					err = r.send(message{Kind: "compare"})
					r.beginScan()
				}
			default:
				if r.offer.stage != "" && (act == "cancel:"+r.offer.key || act == r.offer.stage+":"+r.offer.key) {
					err = r.transferAction(act == "cancel:"+r.offer.key)
				} else if r.host && (r.deadline == nil || r.offer.stage == "send") {
					err = r.selectSong(act)
				}
			}
		case b := <-batches:
			if b.msg.Kind == "sizes" || b.msg.Kind == "hashes" {
				r.outstanding++
			}
			if b.progress != "" {
				r.mu.Lock()
				r.progress = b.progress
				r.mu.Unlock()
			}
			if b.msg.Kind == "hashes" {
				for j, id := range b.msg.IDs {
					if _, ok := r.local[id]; !ok {
						r.local[id] = b.songs[j]
						if r.remote[id] {
							r.matchSong(id)
						}
					}
				}
			}
			if b.msg.Kind == "scanError" {
				r.scanFailed()
			}
			if b.msg.Kind == "compared" {
				r.done = true
				r.scanSummary = b.progress
				r.scanFinished()
			}
			if b.msg.Kind != "" {
				err = r.send(b.msg)
			}
		case v := <-r.checked:
			r.checked = nil
			if v.id == "" && !r.host && r.target.id != "" {
				r.showOffer("wait", "", "No identical copy found")
				err = r.send(message{Kind: "need", Seq: r.seq})
			} else if v.id == "" {
				err = r.end("No identical copy found", "missing")
			} else {
				r.target = v
				if r.host {
					r.note("Checking your friend's copy")
					err = r.send(message{Kind: "prepare", Seq: r.seq, ID: v.id, Size: v.song.size, Copy: canOffer(v.song)})
				} else {
					r.note("Song verified")
					err = r.send(message{Kind: "ready", Seq: r.seq, ID: v.id})
				}
			}
		case <-r.start:
			r.start = nil
			now, e := inspect(r.root, r.target.song.path)
			if e != nil || now != r.target.song {
				err = r.end("Song changed", "missing")
			} else if e := r.load(r.ctx, now); e != nil {
				err = r.end(e.Error(), "failed")
			} else {
				r.active = true
				r.deadline = nil
				r.mu.Lock()
				r.busy = false
				r.playing = true
				r.status = path.Base(now.path)
				r.mu.Unlock()
				r.sent = time.Time{}
			}
		case <-r.deadline:
			if r.offer.stage != "" {
				err = r.end("Transfer timed out", "cancel")
			} else {
				err = r.end("Song check timed out", "failed")
			}
		case now := <-tick.C:
			if now.Sub(lastPacket) > 15*time.Second {
				return errLink
			}
			if r.host && !now.Before(ping) {
				r.pingAt = r.now()
				err = r.send(message{Kind: "ping", At: r.pingAt})
				ping = now.Add(2 * time.Second)
			}
			if err == nil && r.active && r.host {
				err = r.syncPlayer(now)
			}
		}
		if err != nil {
			return err
		}
	}
}

func (r *room) beginScan() {
	if !r.optedIn || !r.peerIn || r.stopScan != nil {
		return
	}
	r.mu.Lock()
	r.progress = "Reading your card"
	r.mu.Unlock()
	ctx, cancel := context.WithCancel(r.ctx)
	r.stopScan = cancel
	r.workers.Go(func() { compare(ctx, r.root, r.match, r.peerSizes, r.batches) })
}

func (r *room) matchSong(id string) {
	r.mu.Lock()
	r.shared = append(r.shared, choice{id, r.local[id].path})
	r.mu.Unlock()
}

func (r *room) scanFailed() {
	if r.stopScan != nil {
		r.stopScan()
	}
	r.note("Card scan failed or too many songs")
	r.mu.Lock()
	r.progress = "Scan stopped"
	r.mu.Unlock()
}
func (r *room) scanFinished() {
	if !r.done {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.peerDone {
		r.progress = r.scanSummary
	} else {
		r.progress = "Waiting for the other card"
	}
}

func (r *room) receive(m message) error {
	switch m.Kind {
	case "bye":
		return errors.New("Your friend left")
	case "ping":
		if !r.host {
			return r.send(message{Kind: "pong", At: r.now(), Echo: m.At})
		}
	case "pong":
		if r.host && m.Echo == r.pingAt {
			dt := r.now() - m.Echo
			if dt >= 0 && dt <= 3000 && (!r.synced || dt <= r.roundTrip+10) {
				r.synced = true
				r.roundTrip = dt
				r.offset = m.At - m.Echo - dt/2
			}
		}
	case "compare":
		r.peerIn = true
		r.mu.Lock()
		r.requested = true
		r.mu.Unlock()
		r.beginScan()
	case "sizes", "hashes":
		if !r.peerIn || !r.optedIn || len(m.IDs) > batchSize || r.peerDone {
			return errLink
		}
		for _, id := range m.IDs {
			if !validID(id) {
				return errLink
			}
			if m.Kind == "sizes" {
				if r.listed || len(r.sizes) >= maxSongs {
					return errLink
				}
				r.sizes[id] = true
			} else if !r.remote[id] {
				if !r.listed || len(r.remote) >= maxSongs {
					return errLink
				}
				r.remote[id] = true
				if _, ok := r.local[id]; ok {
					r.matchSong(id)
				}
			}
		}
		return r.send(message{Kind: "ack"})
	case "ack":
		if r.outstanding > 0 {
			r.outstanding--
		}
	case "listed":
		if !r.peerIn || !r.optedIn || r.listed {
			return errLink
		}
		r.listed = true
		r.peerSizes <- r.sizes
		r.sizes = nil
	case "compared":
		r.peerDone = true
		r.scanFinished()
	case "scanError":
		r.scanFailed()
	case "prepare":
		if r.host || m.Seq <= r.seq || !validID(m.ID) || m.Size <= 0 {
			return errLink
		}
		r.reset()
		r.seq = m.Seq
		s := r.local[m.ID]
		if s.path == "" {
			s, _ = inspect(r.root, r.read().path)
		}
		if m.Copy && m.Size <= maxCopySize {
			r.target = verified{song{size: m.Size}, m.ID}
		}
		r.check(s, m.Size, m.ID)
	case "need", "offer", "accept", "received", "chunk", "cancel":
		if m.Seq == r.seq {
			return r.transferMessage(m)
		}
	case "ready":
		if r.host && r.deadline != nil && r.start == nil && m.Seq == r.seq && m.ID != "" && m.ID == r.target.id {
			if r.offer.stage != "" {
				if r.offer.stage != "sending" || r.xfer.pos != r.target.song.size {
					return nil
				}
				r.copied()
			}
			if !r.synced {
				return r.end("Waiting for the connection", "failed")
			}
			delay := max(900, 2*r.roundTrip+200)
			start := r.now() + delay
			r.schedule(delay)
			return r.send(message{Kind: "start", Seq: r.seq, At: start + r.offset})
		}
	case "start":
		if !r.host && r.deadline != nil && r.start == nil && m.Seq == r.seq && r.target.song.path != "" {
			delay := m.At - r.now()
			if delay < 0 || delay > 6500 {
				return r.end("Connection too slow", "failed")
			}
			r.schedule(delay)
		}
	case "state":
		if !r.host && r.active && m.Seq == r.seq {
			local := r.read()
			if local.path != r.target.song.path || (local.status != "playing" && local.status != "paused") {
				return r.end("Song ended", "ended")
			}
			if cmd := follow(local, m.Playing, m.Sec); cmd != "" {
				if err := r.command(r.ctx, cmd); err != nil {
					return r.end(err.Error(), "failed")
				}
			}
		}
	case "missing", "failed", "ended":
		if m.Seq == r.seq {
			reason := map[string]string{"missing": "No identical copy found", "failed": "Your friend could not play", "ended": "Song ended"}
			r.reset()
			r.note(reason[m.Kind])
		}
	}
	return nil
}

func (r *room) selectSong(id string) error {
	s, ok := r.local[id]
	name, chosen := strings.CutPrefix(id, "file:")
	if id == "current" || chosen {
		if !chosen {
			name = r.read().path
		}
		var err error
		s, err = inspect(r.root, name)
		if err != nil {
			r.note(err.Error())
			return nil
		}
		id = ""
	} else if !ok || !r.remote[id] {
		return nil
	}
	if r.active || r.offer.stage != "" {
		if err := r.end("Choosing another song", "ended"); err != nil {
			return err
		}
	}
	r.seq++
	r.check(s, s.size, id)
	return nil
}

func (r *room) check(s song, size int64, id string) {
	r.mu.Lock()
	r.busy = true
	r.status = "Verifying the file"
	r.mu.Unlock()
	ctx, cancel := context.WithCancel(r.ctx)
	r.abortCheck = cancel
	r.deadline = time.After(3 * time.Minute)
	result := make(chan verified, 1)
	r.checked = result
	r.workers.Go(func() { result <- verify(ctx, r.root, r.match, r.host, s, size, id) })
}

func (r *room) schedule(ms int64) {
	r.start = time.After(time.Duration(ms) * time.Millisecond)
	r.note("Starting together")
}

func (r *room) syncPlayer(now time.Time) error {
	state := r.read()
	if state.path != r.target.song.path || (state.status != "playing" && state.status != "paused") {
		return r.end("Song ended", "ended")
	}
	if r.last == state && now.Sub(r.sent) < 2*time.Second {
		return nil
	}
	r.sent, r.last = now, state
	return r.send(message{Kind: "state", Seq: r.seq, Sec: state.sec, Playing: state.status == "playing"})
}

// Never pause a different track the listener has selected in the meantime.
func (r *room) pauseLocal() {
	if cur := r.read(); cur.path == r.target.song.path && cur.status == "playing" {
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		r.command(ctx, "pause")
	}
}

func (r *room) reset() {
	r.closeTransfer()
	if r.abortCheck != nil {
		r.abortCheck()
	}
	if r.active {
		r.pauseLocal()
	}
	r.target = verified{}
	r.start, r.deadline, r.checked = nil, nil, nil
	r.active = false
	r.mu.Lock()
	r.playing, r.busy = false, false
	r.mu.Unlock()
}
func (r *room) end(text, kind string) error {
	r.reset()
	r.note(text)
	return r.send(message{Kind: kind, Seq: r.seq})
}
