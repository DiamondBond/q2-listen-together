// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/scrypt"
)

// A fresh invitation, five groups of four digits on the Q2's keyboard.
func invite() string {
	n, err := rand.Int(rand.Reader, new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil))
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%020d", n)
}

func parseCode(s string) string {
	s = strings.NewReplacer(" ", "", "-", "").Replace(s)
	if len(s) != 20 || strings.Trim(s, "0123456789") != "" {
		return ""
	}
	return s
}

type secret [32]byte

func (k secret) token(domain, value string) string {
	m := hmac.New(sha256.New, k[:])
	m.Write([]byte(domain + "\x00" + value))
	return hex.EncodeToString(m.Sum(nil))
}

type envelope struct {
	ID      string     `json:"id"`
	Pub     string     `json:"pubkey"`
	Created int64      `json:"created_at"`
	Kind    int        `json:"kind"`
	Tags    [][]string `json:"tags"`
	Content string     `json:"content"`
	Sig     string     `json:"sig"`
}

// All serialized strings here are hex, decimal or base64 (no JSON escapes).
func (e envelope) digest() [32]byte {
	b, _ := json.Marshal([]any{0, e.Pub, e.Created, e.Kind, e.Tags, e.Content})
	return sha256.Sum256(b)
}

const eventKind = 21479 // NIP-01 ephemeral range
type invitation struct {
	topic  string
	box    cipher.AEAD
	signer *btcec.PrivateKey
	match  secret
}

func newInvitation(code string) (*invitation, error) {
	// Derive the public topic through the same slow KDF as the encryption key.
	b, err := scrypt.Key([]byte(code), []byte("q2-listen-together/v1"), 8192, 8, 1, 96)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(b[:32])
	if err != nil {
		return nil, err
	}
	box, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	signer, err := btcec.NewPrivateKey()
	if err != nil {
		return nil, err
	}
	return &invitation{hex.EncodeToString(b[32:64]), box, signer, secret(b[64:])}, nil
}

type intro struct {
	Role    string
	Session string
	SDP     string
}

func (i *invitation) publish(v intro) ([]byte, error) {
	plain, _ := json.Marshal(v)
	encrypted := i.box.Seal(nil, nil, plain, []byte(i.topic))
	e := envelope{
		Kind: eventKind, Created: time.Now().Unix(), Tags: [][]string{{"t", i.topic}},
		Pub:     hex.EncodeToString(schnorr.SerializePubKey(i.signer.PubKey())),
		Content: base64.StdEncoding.EncodeToString(encrypted),
	}
	id := e.digest()
	sig, err := schnorr.Sign(i.signer, id[:])
	if err != nil {
		return nil, err
	}
	e.ID = hex.EncodeToString(id[:])
	e.Sig = hex.EncodeToString(sig.Serialize())
	return json.Marshal([]any{"EVENT", e})
}

func (i *invitation) read(data []byte, want string) (intro, bool) {
	var parts []json.RawMessage
	var e envelope
	if json.Unmarshal(data, &parts) != nil || len(parts) != 3 || string(parts[0]) != `"EVENT"` ||
		string(parts[1]) != `"q2"` || json.Unmarshal(parts[2], &e) != nil ||
		e.Kind != eventKind || len(e.Tags) != 1 || len(e.Tags[0]) != 2 || e.Tags[0][0] != "t" || e.Tags[0][1] != i.topic {
		return intro{}, false
	}
	now := time.Now().Unix()
	if e.Created < now-180 || e.Created > now+180 {
		return intro{}, false
	}
	b, err := base64.StdEncoding.DecodeString(e.Content)
	if err != nil {
		return intro{}, false
	}
	b, err = i.box.Open(nil, nil, b, []byte(i.topic))
	var v intro
	if err != nil || json.Unmarshal(b, &v) != nil || v.Role != want || len(v.Session) != 32 || v.SDP == "" {
		return intro{}, false
	}
	id := e.digest()
	if e.ID != hex.EncodeToString(id[:]) {
		return intro{}, false
	}
	pub, err := hex.DecodeString(e.Pub)
	if err != nil {
		return intro{}, false
	}
	pk, err := schnorr.ParsePubKey(pub)
	if err != nil {
		return intro{}, false
	}
	raw, err := hex.DecodeString(e.Sig)
	if err != nil {
		return intro{}, false
	}
	sig, err := schnorr.ParseSignature(raw)
	return v, err == nil && sig.Verify(id[:], pk)
}

// Every connection subscribes independently. A slow or dead relay cannot
// stall the others. All sockets and their goroutines end before playback.
type relays struct {
	in     chan []byte
	out    []chan []byte
	joined chan struct{}
	stop   context.CancelFunc
	wg     sync.WaitGroup
}

func subscribe(ctx context.Context, urls []string, topic string) *relays {
	ctx, cancel := context.WithCancel(ctx)
	r := &relays{in: make(chan []byte, 16), joined: make(chan struct{}, len(urls)), stop: cancel}
	req, _ := json.Marshal([]any{"REQ", "q2", map[string]any{"kinds": []int{eventKind}, "#t": []string{topic}, "limit": 0}})
	for _, url := range urls {
		send := make(chan []byte, 1)
		r.out = append(r.out, send)
		r.wg.Go(func() {
			for ctx.Err() == nil {
				r.connect(ctx, url, req, send)
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
		})
	}
	return r
}
func (r *relays) close() { r.stop(); r.wg.Wait() }

func (r *relays) connect(ctx context.Context, url string, req []byte, out <-chan []byte) {
	dial := websocket.Dialer{HandshakeTimeout: 7 * time.Second}
	c, resp, err := dial.DialContext(ctx, url, nil)
	if resp != nil {
		resp.Body.Close()
	}
	if err != nil {
		return
	}
	defer c.Close()
	c.SetReadLimit(32 << 10)
	write := func(data []byte) error {
		c.SetWriteDeadline(time.Now().Add(3 * time.Second))
		return c.WriteMessage(websocket.TextMessage, data)
	}
	if write(req) != nil {
		return
	}
	select {
	case r.joined <- struct{}{}:
	default:
	}
	done := make(chan struct{})
	r.wg.Go(func() {
		defer close(done)
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			select {
			case r.in <- data:
			case <-ctx.Done():
				return
			}
		}
	})
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case data := <-out:
			if write(data) != nil {
				return
			}
		}
	}
}
func (r *relays) broadcast(data []byte) {
	for _, out := range r.out {
		select {
		case out <- data:
		default:
		}
	}
}
