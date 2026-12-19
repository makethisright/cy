package dns

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"time"
)

// udpTry is how long one UDP attempt waits for the upstream before retrying.
var udpTry = 2 * time.Second

// Upstream forwards query to upstreams (host IPs on port 53).
func Upstream(ctx context.Context, upstreams []string, query []byte) ([]byte, error) {
	addrs := make([]string, len(upstreams))
	for i, ip := range upstreams {
		addrs[i] = net.JoinHostPort(ip, "53")
	}
	return forward(ctx, addrs, query)
}

// forward tries up to two UDP attempts and falls back to TCP on truncation
// (glibc treats a truncated UDP answer as empty rather than retrying over TCP).
func forward(ctx context.Context, upstreams []string, query []byte) ([]byte, error) {
	var (
		ans  []byte
		err  error
		addr string
	)
	for try := range 2 {
		addr = upstreams[try%len(upstreams)]
		if ans, err = exchange(ctx, "udp", addr, query); err == nil || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	if truncated(ans) {
		return exchange(ctx, "tcp", addr, query)
	}
	return ans, nil
}

func exchange(ctx context.Context, network, addr string, query []byte) ([]byte, error) {
	c, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(5 * time.Second)
	}
	if try := time.Now().Add(udpTry); network == "udp" && try.Before(deadline) {
		deadline = try
	}
	c.SetDeadline(deadline)

	var ans []byte
	if network == "udp" {
		if _, err := c.Write(query); err != nil {
			return nil, err
		}
		buf := make([]byte, 65535)
		n, err := c.Read(buf)
		if err != nil {
			return nil, err
		}
		ans = buf[:n]
	} else {
		if err := writeTCP(c, query); err != nil {
			return nil, err
		}
		if ans, err = readTCP(c); err != nil {
			return nil, err
		}
	}
	if len(ans) < 12 || len(query) < 2 || ans[0] != query[0] || ans[1] != query[1] || ans[2]&0x80 == 0 {
		return nil, errors.New("upstream answer is short, not a response, or has the wrong ID")
	}
	return ans, nil
}

func readTCP(r io.Reader) ([]byte, error) {
	var size [2]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	msg := make([]byte, binary.BigEndian.Uint16(size[:]))
	_, err := io.ReadFull(r, msg)
	return msg, err
}

func writeTCP(w io.Writer, msg []byte) error {
	_, err := w.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(msg))), msg...))
	return err
}

// truncated reports whether a DNS message has the TC flag set.
func truncated(msg []byte) bool { return len(msg) > 2 && msg[2]&0x02 != 0 }
