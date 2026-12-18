package agent

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"golang.org/x/net/websocket"
)

const maxWSMessage = 1 << 20

type wsFrame struct {
	op   byte
	data []byte
}

var frameCodec = websocket.Codec{
	Marshal:   func(v any) ([]byte, byte, error) { f := v.(wsFrame); return f.data, f.op, nil },
	Unmarshal: func(data []byte, op byte, v any) error { f := v.(*wsFrame); f.op, f.data = op, data; return nil },
}

// WSConn is a framed WebSocket connection over an upgraded HTTP stream.
// Reads are single-goroutine; writes are safe for concurrent use.
type WSConn struct {
	ws  *websocket.Conn
	wmu sync.Mutex
}

func wrapWS(ws *websocket.Conn) *WSConn {
	ws.MaxPayloadBytes = maxWSMessage
	return &WSConn{ws: ws}
}

// ExecHandler upgrades HTTP requests to a WebSocket and hands each connection to fn.
func ExecHandler(fn func(*WSConn)) http.Handler {
	return websocket.Server{
		Handshake: func(*websocket.Config, *http.Request) error { return nil },
		Handler:   func(ws *websocket.Conn) { fn(wrapWS(ws)) },
	}
}

func dialWS(conn net.Conn, path string) (*WSConn, error) {
	cfg, err := websocket.NewConfig("ws://cyac"+path, "http://cyac")
	if err != nil {
		return nil, err
	}
	ws, err := websocket.NewClient(cfg, conn)
	if err != nil {
		return nil, err
	}
	return wrapWS(ws), nil
}

// ReadFrame reads the next binary data frame or JSON control message.
func (c *WSConn) ReadFrame() (data []byte, ctrl *ExecMessage, err error) {
	var f wsFrame
	if err := frameCodec.Receive(c.ws, &f); err != nil {
		return nil, nil, err
	}
	switch f.op {
	case websocket.BinaryFrame:
		return f.data, nil, nil
	case websocket.TextFrame:
		var msg ExecMessage
		if err := json.Unmarshal(f.data, &msg); err != nil {
			return nil, nil, err
		}
		return nil, &msg, nil
	default:
		return nil, nil, fmt.Errorf("websocket: unexpected opcode %d", f.op)
	}
}

// WriteBinary sends raw terminal bytes as a binary frame.
func (c *WSConn) WriteBinary(data []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return frameCodec.Send(c.ws, wsFrame{op: websocket.BinaryFrame, data: data})
}

// WriteControl sends a JSON ExecMessage as a text frame.
func (c *WSConn) WriteControl(msg ExecMessage) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return frameCodec.Send(c.ws, wsFrame{op: websocket.TextFrame, data: raw})
}

// Close aborts any blocked writer and closes the underlying connection.
func (c *WSConn) Close() error {
	_ = c.ws.SetDeadline(time.Now())
	return c.ws.Close()
}
