// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const appID = "q2-listen-together"

type player struct{ tmp string }

func (p player) file(suffix string) string { return filepath.Join(p.tmp, appID+suffix) }

func write(path, text string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".listen-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(text)
	if closeErr := f.Close(); err != nil {
		return err
	} else if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

type playback struct {
	path, status string
	sec          int
}

func (p player) read() playback {
	b, err := os.ReadFile(filepath.Join(p.tmp, "q2-player"))
	if err != nil {
		return playback{}
	}
	var state playback
	local := false
	for line := range strings.SplitSeq(string(b), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "owner":
			local = v == "player"
		case "path":
			if strings.HasPrefix(v, cardPrefix) {
				state.path = strings.TrimPrefix(v, cardPrefix)
			}
		case "status":
			state.status = v
		case "sec":
			state.sec, _ = strconv.Atoi(v)
		case "cuestart", "cueend":
			if v != "0" {
				return playback{}
			}
		}
	}
	if !local || !audio(state.path) {
		return playback{}
	}
	return state
}

// Only the session loop writes commands. Never relay arbitrary command text.
func (p player) command(ctx context.Context, cmd string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var nonce [10]byte
	rand.Read(nonce[:])
	seq := hex.EncodeToString(nonce[:])
	req := p.file(".player")
	if err := write(req, seq+"\n"+cmd+"\n"); err != nil {
		return err
	}
	defer os.Remove(req)
	t := time.NewTicker(15 * time.Millisecond)
	defer t.Stop()
	timeout := time.NewTimer(2500 * time.Millisecond)
	defer timeout.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout.C:
			return errors.New("Player did not answer")
		case <-t.C:
			b, _ := os.ReadFile(req + ".done")
			s := strings.TrimSpace(string(b))
			if s == seq+" ok" {
				return nil
			}
			if strings.HasPrefix(s, seq+" error ") {
				if _, why, ok := strings.Cut(s, ": "); ok {
					return errors.New(why)
				}
				return errors.New("Player refused the song")
			}
		}
	}
}

func (p player) load(ctx context.Context, s song) error {
	if !audio(s.path) {
		return errors.New("Invalid song")
	}
	if err := write(p.file(".list"), cardPrefix+s.path+"\n"); err != nil {
		return err
	}
	defer os.Remove(p.file(".list"))
	if err := p.command(ctx, "load 0"); err != nil {
		return err
	}
	// The answer precedes the firmware's next player state snapshot.
	for range 50 {
		if st := p.read(); st.path == s.path && st.status == "playing" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return errors.New("Song did not start")
}

// The firmware reports and seeks in whole seconds. A one-tick difference
// can just be two Q2s sampling on opposite sides of a second boundary.
func follow(state playback, playing bool, sec int) string {
	var commands []string
	if !playing && state.status == "playing" {
		commands = append(commands, "pause")
	}
	if state.sec >= 0 && sec >= 0 && sec <= 2147483 &&
		(state.sec-sec >= 2 || sec-state.sec >= 2 || (!playing && state.sec != sec)) {
		commands = append(commands, fmt.Sprintf("seek %d", int64(sec)*1000))
	}
	if playing && state.status == "paused" {
		commands = append(commands, "play")
	}
	return strings.Join(commands, "\n")
}
