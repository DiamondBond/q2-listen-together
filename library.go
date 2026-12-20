// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	cardPrefix = "/mnt/mmc/"
	maxSongs   = 30000
	batchSize  = 80
)

type song struct {
	path           string // always chosen locally, relative to the card root
	size, modified int64
}

func audio(name string) bool {
	if !fs.ValidPath(name) || len(name) > 1000 || strings.ContainsAny(name, "\x00\t\n\r\\") ||
		strings.HasPrefix(name, ".") || strings.Contains(name, "/.") || !utf8.ValidString(name) {
		return false
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".mp3", ".flac", ".wav", ".aif", ".aiff", ".m4a", ".aac", ".ogg", ".opus", ".ape", ".wv", ".dsf", ".dff", ".wma", ".mp2", ".mpc", ".alac", ".m4b":
		return true
	}
	return false
}

func inspect(root *os.Root, name string) (song, error) {
	if !audio(name) {
		return song{}, errors.New("Select a local music file")
	}
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return song{}, errors.New("Song unavailable")
	}
	return song{name, info.Size(), info.ModTime().UnixNano()}, nil
}

// Read only visible music on the card. The visitor may stop early.
func walk(ctx context.Context, root *os.Root, visit func(song) bool) error {
	count := 0
	return fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if name == "." {
				return err
			}
			return nil
		}
		if d.IsDir() {
			if name != "." && strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && audio(name) {
			s, err := inspect(root, name)
			if err == nil {
				count++
				if count > maxSongs {
					return fmt.Errorf("Limit of %d songs", maxSongs)
				}
				if !visit(s) {
					return fs.SkipAll
				}
			}
		}
		return nil
	})
}

func digestFile(ctx context.Context, root *os.Root, s song) (string, error) {
	f, err := root.Open(s.path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 64<<10)
	var total int64
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		n, err := f.Read(buf)
		total += int64(n)
		h.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	if cur, err := inspect(root, s.path); err != nil || cur != s || total != s.size {
		return "", errors.New("Song changed")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Cache paths stay relative to the open card root.
func cachePath() string {
	if dir, ok := strings.CutPrefix(os.Getenv("Q2_APP_DIR"), cardPrefix); ok && fs.ValidPath(dir) {
		return path.Join(dir, "hashes.tsv")
	}
	return ".listen-together/hashes.tsv"
}

// A cache entry is only a discovery hint. Re-read both files before playback.
func readCache(root *os.Root) map[song]string {
	cache := make(map[song]string)
	f, err := root.Open(cachePath())
	if err != nil {
		return cache
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for len(cache) < maxSongs && sc.Scan() {
		parts := strings.Split(sc.Text(), "\t")
		if len(parts) != 4 || !audio(parts[3]) || !validID(parts[0]) {
			continue
		}
		size, _ := strconv.ParseInt(parts[1], 10, 64)
		modified, _ := strconv.ParseInt(parts[2], 10, 64)
		cache[song{parts[3], size, modified}] = parts[0]
	}
	return cache
}

func saveCache(ctx context.Context, root *os.Root, songs []song, cache map[song]string) {
	cacheName := cachePath()
	tmp := cacheName + ".new"
	root.Remove(tmp)
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	b := bufio.NewWriter(f)
	for _, s := range songs {
		if ctx.Err() != nil {
			break
		}
		if h := cache[s]; h != "" {
			fmt.Fprintf(b, "%s\t%d\t%d\t%s\n", h, s.size, s.modified, s.path)
		}
	}
	err = b.Flush()
	if f.Close() != nil || err != nil || ctx.Err() != nil || root.Rename(tmp, cacheName) != nil {
		root.Remove(tmp)
	}
}

func validID(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

type batch struct {
	msg      message
	songs    []song
	progress string
}

func (k secret) sizeID(s song) string { return k.token("size", strconv.FormatInt(s.size, 10)) }

// The worker streams size tokens first, then only reads files of a size on
// both cards. Only msg goes over WebRTC. Pathnames and cache stay local.
func compare(ctx context.Context, root *os.Root, k secret, peer <-chan map[string]bool, out chan<- batch) {
	emit := func(b batch) bool {
		select {
		case out <- b:
			return true
		case <-ctx.Done():
			return false
		}
	}
	var songs []song
	if err := walk(ctx, root, func(s song) bool { songs = append(songs, s); return true }); err != nil {
		emit(batch{msg: message{Kind: "scanError"}})
		return
	}
	for j := 0; j < len(songs); j += batchSize {
		m := message{Kind: "sizes"}
		for _, s := range songs[j:min(j+batchSize, len(songs))] {
			m.IDs = append(m.IDs, k.sizeID(s))
		}
		if !emit(batch{msg: m}) {
			return
		}
	}
	emit(batch{msg: message{Kind: "listed"}, progress: fmt.Sprintf("%d songs on your card", len(songs))})
	var sizes map[string]bool
	select {
	case sizes = <-peer:
	case <-ctx.Done():
		return
	}
	cache := readCache(root)
	dirty := false
	unreadable := 0
	b := batch{msg: message{Kind: "hashes"}}
	last := time.Now()
	for j, s := range songs {
		if ctx.Err() != nil {
			return
		}
		if !sizes[k.sizeID(s)] {
			continue
		}
		h := cache[s]
		if h == "" {
			emit(batch{progress: fmt.Sprintf("Checking %d of %d", j+1, len(songs))})
			var err error
			h, err = digestFile(ctx, root, s)
			if err != nil {
				unreadable++
				continue
			}
			cache[s] = h
			dirty = true
		}
		b.songs = append(b.songs, s)
		b.msg.IDs = append(b.msg.IDs, k.token("song", h))
		if len(b.songs) == batchSize || time.Since(last) > time.Second {
			if !emit(b) {
				return
			}
			b = batch{msg: message{Kind: "hashes"}}
			last = time.Now()
		}
	}
	if len(b.songs) > 0 {
		emit(b)
	}
	if dirty {
		saveCache(ctx, root, songs, cache)
	}
	progress := "Compared both cards"
	if unreadable > 0 {
		progress = fmt.Sprintf("%d unreadable files", unreadable)
	}
	emit(batch{msg: message{Kind: "compared"}, progress: progress})
}

type verified struct {
	song song
	id   string
}

// A one-song invitation also works without a library scan. Try the local
// selection first, then look for that size anywhere on this card.
func verify(ctx context.Context, root *os.Root, k secret, host bool, first song, size int64, id string) verified {
	var result verified
	check := func(s song) bool {
		if (!host && s.size != size) || s.path == "" {
			return false
		}
		h, err := digestFile(ctx, root, s)
		if err != nil {
			return false
		}
		got := k.token("song", h)
		if id != "" && got != id {
			return false
		}
		result = verified{s, got}
		return true
	}
	if !check(first) && !host {
		walk(ctx, root, func(s song) bool { return s.path == first.path || !check(s) })
	}
	return result
}
