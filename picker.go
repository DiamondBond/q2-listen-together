// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"crypto/rand"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/DiamondBond/q2-listen-together/internal/q2spot"
)

var songSearch = row{Kind: "search", Title: "Search songs", Subtitle: "Search filenames and folders"}

// The host builds this list on first use. Only paths are needed. No tags,
// hashes or search terms go to the guest when the host browses.
type picker struct {
	key     string
	names   []string
	done    bool
	problem string

	// A live page is polled repeatedly. Filter only newly discovered songs
	// until the host changes the search or opens a different folder.
	op, arg    string
	examined   int
	matches    []int
	lastFolder string
}

func (r *room) beginPicker() {
	p := &r.picker
	if !r.host || p.key != "" {
		return
	}
	r.mu.Lock()
	p.key = rand.Text() + ":"
	r.mu.Unlock()
	r.workers.Go(func() {
		err := walk(r.ctx, r.root, func(s song) bool {
			r.mu.Lock()
			p.names = append(p.names, s.path)
			r.mu.Unlock()
			return true
		})
		r.mu.Lock()
		p.done = true
		if err != nil {
			p.problem = "Could not read the whole card"
			if len(p.names) == maxSongs {
				p.problem = fmt.Sprintf("Showing first %d songs", maxSongs)
			}
		}
		r.mu.Unlock()
	})
}

// A button identifies one entry in this room's append-only list. Never
// accept a path from an action, or reuse a button from a previous room.
func (p *picker) resolve(key string) string {
	raw, ok := strings.CutPrefix(key, p.key)
	i, err := strconv.Atoi(raw)
	if p.key == "" || !ok || err != nil || i < 0 || i >= len(p.names) {
		return ""
	}
	return p.names[i]
}

// WalkDir visits each directory's descendants together. Collapse them into
// one row, except when the escaped folder wouldn't fit the Q2's arguments.
func folder(name, prefix string) string {
	dir, _, ok := strings.Cut(name[len(prefix):], "/")
	if !ok {
		return ""
	}
	next := prefix + dir + "/"
	if len(next) > 380/3 && len(q2spot.Escape(next)) > 380 {
		return ""
	}
	return next
}

func (p *picker) page(op, arg, cursor, status string) reply {
	prefix := ""
	if op == "browse" && arg != "." {
		prefix = arg
	}
	if p.op != op || p.arg != arg {
		p.op, p.arg = op, arg
		p.examined, p.matches, p.lastFolder = 0, p.matches[:0], ""
	}
	words := strings.Fields(strings.ToLower(arg))
next:
	for i := p.examined; i < len(p.names); i++ {
		name := p.names[i]
		if op == "search" {
			lower := strings.ToLower(name)
			for _, word := range words {
				if !strings.Contains(lower, word) {
					continue next
				}
			}
		} else {
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			dir := folder(name, prefix)
			if dir != "" && dir == p.lastFolder {
				continue
			}
			p.lastFolder = dir
		}
		p.matches = append(p.matches, i)
	}
	p.examined = len(p.names)

	count := len(p.matches)
	unit := "result"
	if op == "browse" {
		unit = "item"
	}
	if count != 1 {
		unit += "s"
	}
	label := fmt.Sprintf("%d %s", count, unit)
	if !p.done {
		label = fmt.Sprintf("Scanning · %d songs", len(p.names))
	} else if count == 0 {
		label = "No songs found"
		status = "Try another name or folder"
	}
	page := live(songSearch, info(label, status))
	if p.problem != "" {
		page.Rows = append(page.Rows, info(p.problem, ""))
	}
	start, _ := strconv.Atoi(cursor)
	if start < 0 || start >= count {
		start = 0
	}
	// Even two 255-byte labels made entirely of percent signs fit the
	// 64 KiB reply after Q2SPOT escaping at 40 songs per page.
	end := min(start+40, count)
	for _, i := range p.matches[start:end] {
		name := p.names[i]
		if op == "browse" {
			if dir := folder(name, prefix); dir != "" {
				page.Rows = append(page.Rows, row{Kind: "list", URI: "browse", Context: dir, Title: path.Base(dir), Subtitle: "Folder"})
				continue
			}
		}
		item := action("choose", path.Base(name), path.Dir(name))
		if item.Subtitle == "." {
			item.Subtitle = "Card"
		}
		item.Context = p.key + strconv.Itoa(i)
		page.Rows = append(page.Rows, item)
	}
	if end < count {
		page.Cursor = strconv.Itoa(end)
	}
	return page
}
