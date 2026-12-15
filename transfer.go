// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const (
	inbox       = "Music/ListenTogether"
	maxCopySize = 1<<32 - 1 // FAT32
	chunkSize   = 8192 - 5  // prefix and selection number
	ackEvery    = 8 * chunkSize
)

// The menu key binds a tap to this offer, even if the menu is stale.
type fileOffer struct {
	stage, key, name string
	size             int64
}

type transfer struct {
	file       *os.File
	part       string
	hash       hash.Hash
	pos, acked int64
}

func validName(name string) bool {
	return len(name) <= 240 && audio(name) && !strings.ContainsAny(name, "/:*?\"<>|") &&
		strings.TrimSpace(name) == name && strings.IndexFunc(name, func(c rune) bool { return !unicode.IsPrint(c) }) < 0
}

func canOffer(s song) bool {
	return s.size > 0 && s.size <= maxCopySize && validName(path.Base(s.path))
}

func (r *room) showOffer(stage, name, status string) {
	r.deadline = time.After(2 * time.Minute)
	r.mu.Lock()
	r.offer = fileOffer{stage, rand.Text(), name, r.target.song.size}
	r.status, r.busy = status, stage != "send"
	r.mu.Unlock()
}

func (r *room) closeTransfer() {
	if r.xfer.file != nil {
		r.xfer.file.Close()
	}
	if r.xfer.part != "" {
		r.root.Remove(r.xfer.part)
	}
	r.xfer = transfer{}
	r.mu.Lock()
	r.offer = fileOffer{}
	r.mu.Unlock()
}

func (r *room) transferAction(cancel bool) error {
	if cancel {
		return r.end("Transfer cancelled", "cancel")
	}
	f := r.offer
	switch f.stage {
	case "send":
		r.showOffer("wait", f.name, "Waiting for your friend")
		return r.send(message{Kind: "offer", Seq: r.seq, Name: f.name})
	case "accept":
		if err := r.openDownload(); err != nil {
			return r.end(err.Error(), "cancel")
		}
		r.showOffer("receiving", f.name, "Receiving song")
		return r.send(message{Kind: "accept", Seq: r.seq})
	}
	return nil
}

func (r *room) transferMessage(m message) error {
	f := r.offer
	switch m.Kind {
	case "need":
		if r.host && r.deadline != nil && r.start == nil && f.stage == "" && canOffer(r.target.song) {
			r.showOffer("send", path.Base(r.target.song.path), "No identical copy found")
		}
	case "offer":
		if !r.host && f.stage == "wait" {
			if !validName(m.Name) {
				return r.end("Invalid song name", "cancel")
			}
			r.showOffer("accept", m.Name, "Your friend offered a song")
		}
	case "accept":
		if r.host && f.stage == "wait" {
			s, err := inspect(r.root, r.target.song.path)
			if err != nil || s != r.target.song {
				return r.end("Song changed", "cancel")
			}
			r.xfer.file, err = r.root.Open(s.path)
			if err != nil {
				return r.end("Cannot read song", "cancel")
			}
			r.showOffer("sending", f.name, "Sending song")
			return r.sendWindow()
		}
	case "received":
		if r.host && f.stage == "sending" && m.Size == r.xfer.acked+ackEvery && m.Size <= r.xfer.pos {
			r.xfer.acked = m.Size
			return r.sendWindow()
		}
	case "chunk":
		if !r.host && f.stage == "receiving" {
			return r.receiveChunk(m.data)
		}
	case "cancel":
		if f.stage != "" || (!r.host && r.deadline != nil && r.start == nil) {
			r.reset()
			r.note("Transfer cancelled")
		}
	}
	return nil
}

// Two batches in flight keep memory bounded and leave space for pings,
// comparison and cancellation on the same ordered WebRTC channel.
func (r *room) sendWindow() error {
	x := &r.xfer
	var buf [8192]byte
	binary.BigEndian.PutUint32(buf[1:5], r.seq)
	for x.pos < r.offer.size && x.pos-x.acked < 2*ackEvery {
		n := min(chunkSize, r.offer.size-x.pos)
		b := buf[:5+n]
		if _, err := io.ReadFull(x.file, b[5:]); err != nil {
			return r.end("Cannot read song", "cancel")
		}
		if err := r.sendBytes(b); err != nil {
			return err
		}
		x.pos += n
	}
	r.deadline = time.After(45 * time.Second)
	r.note(fmt.Sprintf("Sending · %d%%", x.acked*100/r.offer.size))
	return nil
}

func (r *room) openDownload() error {
	for _, dir := range []string{"Music", inbox} {
		if err := r.root.Mkdir(dir, 0755); err != nil && !os.IsExist(err) {
			return errors.New("Cannot create music folder")
		}
		if d, err := r.root.Lstat(dir); err != nil || !d.IsDir() {
			return errors.New("Invalid music folder")
		}
	}
	part := inbox + "/." + rand.Text() + ".part"
	f, err := r.root.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("Cannot write to card")
	}
	r.xfer = transfer{file: f, part: part, hash: sha256.New()}
	var st syscall.Statfs_t
	if syscall.Fstatfs(int(f.Fd()), &st) == nil && st.Bavail*uint64(st.Bsize) < uint64(r.offer.size)+(1<<20) {
		return errors.New("Not enough space on card")
	}
	return nil
}

func (r *room) receiveChunk(b []byte) error {
	x := &r.xfer
	if len(b) == 0 || int64(len(b)) != min(chunkSize, r.offer.size-x.pos) {
		return r.end("Invalid song data", "cancel")
	}
	if _, err := x.file.Write(b); err != nil {
		return r.end("Cannot write to card", "cancel")
	}
	x.hash.Write(b)
	x.pos += int64(len(b))
	if x.pos == r.offer.size {
		if r.match.token("song", hex.EncodeToString(x.hash.Sum(nil))) != r.target.id {
			return r.end("Song did not match", "cancel")
		}
		s, err := r.saveDownload()
		if err != nil {
			return r.end("Could not save song", "cancel")
		}
		r.target.song = s
		r.copied()
		r.note("Song saved and verified")
		return r.send(message{Kind: "ready", Seq: r.seq, ID: r.target.id})
	}
	if x.pos%ackEvery == 0 {
		r.deadline = time.After(45 * time.Second)
		r.note(fmt.Sprintf("Receiving · %d%%", x.pos*100/r.offer.size))
		return r.send(message{Kind: "received", Seq: r.seq, Size: x.pos})
	}
	return nil
}

// FAT cards have no hard links. Reserve a new name exclusively before
// replacing our own empty file with the completed download.
func (r *room) saveDownload() (song, error) {
	x := &r.xfer
	if st, err := x.file.Stat(); err != nil || st.Size() != r.offer.size {
		return song{}, io.ErrUnexpectedEOF
	}
	if err := x.file.Sync(); err != nil {
		return song{}, err
	}
	err := x.file.Close()
	x.file = nil
	if err != nil {
		return song{}, err
	}
	base := inbox + "/" + r.offer.name
	ext := path.Ext(base)
	for i := 1; i <= 100; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(base, ext), i, ext)
		}
		slot, err := r.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return song{}, err
		}
		if err = slot.Close(); err == nil {
			err = r.root.Rename(x.part, name)
		}
		if err != nil {
			r.root.Remove(name)
			return song{}, err
		}
		x.part = ""
		return inspect(r.root, name)
	}
	return song{}, os.ErrExist
}

func (r *room) copied() {
	r.closeTransfer()
	r.deadline = time.After(45 * time.Second)
	id := r.target.id
	_, known := r.local[id]
	listed := known && r.remote[id]
	r.local[id], r.remote[id] = r.target.song, true
	if !listed {
		r.matchSong(id)
		return
	}
	r.mu.Lock()
	for i := range r.shared {
		if r.shared[i].id == id {
			r.shared[i].name = r.target.song.path
			break
		}
	}
	r.mu.Unlock()
}
