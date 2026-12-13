package agent

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// WebSocket opcodes (RFC 6455, section 5.2).
const (
	opContinuation = 0x0
	OpText         = 0x1
	OpBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

const (
	wsGUID       = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWSMessage = 1 << 20
)

// WSConn is an RFC 6455 WebSocket connection over an upgraded HTTP stream.
// Reads are single-goroutine; writes are safe for concurrent use.
type WSConn struct {
	conn   net.Conn
	r      *bufio.Reader
	wmu    sync.Mutex
	client bool
	closed bool
}

// UpgradeWS completes a server-side WebSocket handshake on w and r.
func UpgradeWS(w http.ResponseWriter, r *http.Request) (*WSConn, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, errors.New("websocket upgrade requires GET")
	}
	if !headerHasToken(r.Header, "Connection", "upgrade") ||
		!strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") ||
		strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		http.Error(w, "bad websocket upgrade", http.StatusBadRequest)
		return nil, errors.New("bad websocket upgrade headers")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", wsAccept(key))
	if err := rw.Flush(); err != nil {
		conn.Close()
		return nil, err
	}
	return &WSConn{conn: conn, r: rw.Reader}, nil
}

// DialWS performs a client-side WebSocket handshake on conn for path.
func DialWS(conn net.Conn, path string) (*WSConn, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])
	req, err := http.NewRequest(http.MethodGet, "http://cyac"+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", key)
	req.Header.Set("Sec-WebSocket-Version", "13")
	if err := req.Write(conn); err != nil {
		return nil, err
	}
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, fmt.Errorf("websocket upgrade %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Upgrade")), "websocket") ||
		resp.Header.Get("Sec-WebSocket-Accept") != wsAccept(key) {
		return nil, errors.New("websocket upgrade: bad server accept")
	}
	return &WSConn{conn: conn, r: r, client: true}, nil
}

func wsAccept(key string) string {
	sum := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func headerHasToken(h http.Header, key, want string) bool {
	for _, v := range h.Values(key) {
		for tok := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), want) {
				return true
			}
		}
	}
	return false
}

// ReadMessage reads the next text or binary message, answering pings and
// returning io.EOF on a close frame.
func (c *WSConn) ReadMessage() (op byte, payload []byte, err error) {
	var msgOp byte
	var buf []byte
	for {
		fin, fop, data, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		// Control frames (high bit set) may appear between fragments.
		if fop&0x8 != 0 {
			if !fin || len(data) > 125 {
				return 0, nil, errors.New("websocket: invalid control frame")
			}
			switch fop {
			case opPing:
				_ = c.WriteMessage(opPong, data)
			case opPong:
			case opClose:
				c.sendClose()
				return 0, nil, io.EOF
			default:
				return 0, nil, fmt.Errorf("websocket: unknown control opcode %d", fop)
			}
			continue
		}
		if fop == opContinuation {
			if msgOp == 0 {
				return 0, nil, errors.New("websocket: unexpected continuation frame")
			}
		} else {
			if msgOp != 0 {
				return 0, nil, errors.New("websocket: nested data frame")
			}
			if fop != OpText && fop != OpBinary {
				return 0, nil, fmt.Errorf("websocket: unknown opcode %d", fop)
			}
			msgOp = fop
		}
		if len(buf)+len(data) > maxWSMessage {
			return 0, nil, fmt.Errorf("websocket: message exceeds %d bytes", maxWSMessage)
		}
		if len(buf) == 0 {
			buf = data
		} else {
			buf = append(buf, data...)
		}
		if fin {
			return msgOp, buf, nil
		}
	}
}

func (c *WSConn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.r, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	if hdr[0]&0x70 != 0 {
		return false, 0, nil, errors.New("websocket: reserved bits set")
	}
	fin = hdr[0]&0x80 != 0
	op = hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	n := uint64(hdr[1] & 0x7f)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	if n > maxWSMessage {
		return false, 0, nil, fmt.Errorf("websocket: frame of %d bytes", n)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.r, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(c.r, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return fin, op, payload, nil
}

// WriteMessage sends one complete frame with opcode op.
func (c *WSConn) WriteMessage(op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	var hdr [14]byte
	hdr[0] = 0x80 | (op & 0x0f)
	var maskBit byte
	if c.client {
		maskBit = 0x80
	}
	n := len(payload)
	hl := 2
	switch {
	case n < 126:
		hdr[1] = maskBit | byte(n)
	case n <= 0xffff:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hl = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hl = 10
	}
	if c.client {
		var mask [4]byte
		if _, err := rand.Read(mask[:]); err != nil {
			return err
		}
		copy(hdr[hl:hl+4], mask[:])
		hl += 4
		if _, err := c.conn.Write(hdr[:hl]); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		masked := make([]byte, n)
		for i, b := range payload {
			masked[i] = b ^ mask[i&3]
		}
		_, err := c.conn.Write(masked)
		return err
	}
	if _, err := c.conn.Write(hdr[:hl]); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	_, err := c.conn.Write(payload)
	return err
}

func (c *WSConn) sendClose() {
	// Bound both a blocked concurrent writer and the close-frame write itself
	// so shutdown never hangs if the peer stops reading.
	_ = c.conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	c.wmu.Lock()
	if !c.closed {
		c.closed = true
		var frame [6]byte
		frame[0] = 0x80 | opClose
		if c.client {
			frame[1] = 0x80
			_, _ = c.conn.Write(frame[:])
		} else {
			_, _ = c.conn.Write(frame[:2])
		}
	}
	c.wmu.Unlock()
}

// Close sends a close frame best-effort and closes the underlying connection.
func (c *WSConn) Close() error {
	c.sendClose()
	return c.conn.Close()
}
