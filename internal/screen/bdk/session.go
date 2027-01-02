// Package bdk implements BloodDesk v4 PIN sessions on an existing WebSocket.
// The worker is a client of the native host and a server for the web viewer.
package bdk

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"

	"github.com/coder/websocket"
)

const (
	headerLen  = 16
	maxPayload = 16 << 20
	challenge  = 3
	proof      = 4
	accepted   = 5
	encrypted  = 15
)

var errProtocol = errors.New("invalid BloodDesk v4 packet")

func frame(kind, flags byte, seq uint32, size int) []byte {
	p := make([]byte, headerLen+size)
	copy(p, "BDK1")
	p[4], p[5] = kind, flags
	binary.LittleEndian.PutUint32(p[8:], seq)
	binary.LittleEndian.PutUint32(p[12:], uint32(size))
	return p
}

func valid(p []byte) bool {
	return len(p) >= headerLen && len(p) <= headerLen+maxPayload && string(p[:4]) == "BDK1" &&
		int(binary.LittleEndian.Uint32(p[12:])) == len(p)-headerLen
}

func receive(ctx context.Context, ws *websocket.Conn, kind, flags byte) ([]byte, error) {
	typ, p, err := ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary || !valid(p) || p[4] != kind || p[5] != flags {
		return nil, errProtocol
	}
	return p, nil
}

// Client signs in to a PIN-only host. The native HTTP token is discarded.
func Client(ctx context.Context, ws *websocket.Conn, pin string) (*Conn, error) {
	p, err := receive(ctx, ws, challenge, 1)
	if err != nil {
		return nil, err
	}
	// 32-byte nonce, X25519 host key and an empty password salt.
	if len(p) != headerLen+65 || p[headerLen+64] != 0 {
		return nil, errProtocol
	}
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	client := key.PublicKey().Bytes()
	conn, response, err := derive(ws, key, p[16:48], p[48:80], client, pin, false)
	if err != nil {
		return nil, err
	}
	// AuthProof flags=2: client key, transcript-bound PIN proof, zero password proof.
	out := frame(proof, 2, 0, 96)
	copy(out[16:], client)
	copy(out[48:], response)
	if err := ws.Write(ctx, websocket.MessageBinary, out); err != nil {
		return nil, err
	}
	if _, err := receive(ctx, ws, accepted, 1); err != nil {
		return nil, err
	}
	return conn, nil
}

// Server establishes an independent session using the authenticated page's
// secret. The viewer has no native HTTP access, so AuthOk has no token.
func Server(ctx context.Context, ws *websocket.Conn, secret string) (*Conn, error) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	out := frame(challenge, 1, 1, 65)
	rand.Read(out[16:48])
	copy(out[48:], key.PublicKey().Bytes())
	if err := ws.Write(ctx, websocket.MessageBinary, out); err != nil {
		return nil, err
	}
	p, err := receive(ctx, ws, proof, 2)
	if err != nil {
		return nil, err
	}
	if len(p) != headerLen+96 {
		return nil, errProtocol
	}
	conn, want, err := derive(ws, key, out[16:48], out[48:80], p[16:48], secret, true)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(want, p[48:80]) != 1 {
		return nil, errors.New("BloodDesk viewer authentication failed")
	}
	if err := ws.Write(ctx, websocket.MessageBinary, frame(accepted, 1, 2, 0)); err != nil {
		return nil, err
	}
	return conn, nil
}

func derive(ws *websocket.Conn, key *ecdh.PrivateKey, nonce, host, client []byte, secret string, server bool) (*Conn, []byte, error) {
	peer := host
	if server {
		peer = client
	}
	public, err := ecdh.X25519().NewPublicKey(peer)
	if err != nil {
		return nil, nil, err
	}
	shared, err := key.ECDH(public)
	if err != nil {
		return nil, nil, err
	}
	h := sha256.New()
	h.Write([]byte("BDK-AUTH-V4:\x02"))
	h.Write(nonce)
	h.Write(host)
	h.Write(client)
	h.Write([]byte(secret))
	response := h.Sum(nil)
	salt := make([]byte, 0, 128)
	for _, field := range [][]byte{nonce, response, host, client} {
		salt = append(salt, field...)
	}
	prk, err := hkdf.Extract(sha256.New, shared, salt)
	if err != nil {
		return nil, nil, err
	}
	c2h, err := newChannel(prk, "bdk4-c2h", 2)
	if err != nil {
		return nil, nil, err
	}
	h2c, err := newChannel(prk, "bdk4-h2c", 1)
	if err != nil {
		return nil, nil, err
	}
	conn := &Conn{ws: ws, tx: c2h, rx: h2c}
	if server {
		conn.tx, conn.rx = h2c, c2h
	}
	return conn, response, nil
}

// Conn supports one reader and one writer. The caller owns the WebSocket.
type Conn struct {
	ws     *websocket.Conn
	tx, rx channel
}

type channel struct {
	aead cipher.AEAD
	dir  byte
	seq  uint32
}

func newChannel(prk []byte, info string, dir byte) (channel, error) {
	key, err := hkdf.Expand(sha256.New, prk, info, 32)
	if err != nil {
		return channel{}, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return channel{}, err
	}
	aead, err := cipher.NewGCM(block)
	return channel{aead: aead, dir: dir}, err
}

// v4 retains the BDK2 record layer. The wire sequence is 32 bits, zero
// extended to 64 bits in the nonce. Close before a direction can wrap.
func (c channel) nonce(seq uint32) []byte {
	n := [12]byte{'B', 'D', '2', c.dir}
	binary.LittleEndian.PutUint32(n[4:], seq)
	return n[:]
}

func (c *Conn) Read(ctx context.Context) ([]byte, error) {
	p, err := receive(ctx, c.ws, encrypted, 1)
	if err != nil {
		return nil, err
	}
	seq := binary.LittleEndian.Uint32(p[8:])
	if seq <= c.rx.seq {
		return nil, errProtocol
	}
	data := p[headerLen:]
	inner, err := c.rx.aead.Open(data[:0], c.rx.nonce(seq), data, []byte("BDK2"))
	if err != nil || !valid(inner) {
		return nil, errProtocol
	}
	c.rx.seq = seq
	return inner, nil
}

func (c *Conn) Write(ctx context.Context, inner []byte) error {
	if c.tx.seq == ^uint32(0) || !valid(inner) || len(inner)+c.tx.aead.Overhead() > maxPayload {
		return errProtocol
	}
	c.tx.seq++
	p := frame(encrypted, 1, c.tx.seq, len(inner)+c.tx.aead.Overhead())
	p = c.tx.aead.Seal(p[:headerLen], c.tx.nonce(c.tx.seq), inner, []byte("BDK2"))
	return c.ws.Write(ctx, websocket.MessageBinary, p)
}
