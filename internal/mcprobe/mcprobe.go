// Package mcprobe is a tiny Minecraft Java protocol client used to decide whether a server is really ready.
// Container "running" and console lines prove nothing about being able to accept a player; a status ping and an
// offline-mode join to the PLAY state do. Packet ids for the configuration state are those of 1.21.9+ (protocol 773/774).
package mcprobe

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"crypto/md5"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

// DefaultProtocol is Minecraft 1.21.11.
const DefaultProtocol = 774

func putVarint(b *bytes.Buffer, v int) {
	u := uint32(v)
	for {
		c := byte(u & 0x7f)
		u >>= 7
		if u != 0 {
			b.WriteByte(c | 0x80)
		} else {
			b.WriteByte(c)
			return
		}
	}
}

func readVarint(r io.ByteReader) (int, error) {
	var n uint32
	for shift := uint(0); shift < 35; shift += 7 {
		c, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		n |= uint32(c&0x7f) << shift
		if c&0x80 == 0 {
			return int(n), nil
		}
	}
	return 0, errors.New("mcprobe: varint too long")
}

func putString(b *bytes.Buffer, s string) {
	putVarint(b, len(s))
	b.WriteString(s)
}

// frame builds a length-prefixed packet (no compression).
func frame(id int, payload []byte) []byte {
	var body bytes.Buffer
	putVarint(&body, id)
	body.Write(payload)
	var out bytes.Buffer
	putVarint(&out, body.Len())
	out.Write(body.Bytes())
	return out.Bytes()
}

type conn struct {
	c          net.Conn
	r          *bufio.Reader
	compressed bool
}

func (c *conn) send(id int, payload []byte) error {
	var body bytes.Buffer
	putVarint(&body, id)
	body.Write(payload)
	var out bytes.Buffer
	if c.compressed {
		// below the compression threshold: data length 0 means "not compressed"
		var inner bytes.Buffer
		putVarint(&inner, 0)
		inner.Write(body.Bytes())
		putVarint(&out, inner.Len())
		out.Write(inner.Bytes())
	} else {
		putVarint(&out, body.Len())
		out.Write(body.Bytes())
	}
	_, err := c.c.Write(out.Bytes())
	return err
}

func (c *conn) read() (id int, payload []byte, err error) {
	n, err := readVarint(c.r)
	if err != nil {
		return 0, nil, err
	}
	if n < 0 || n > 1<<24 {
		return 0, nil, fmt.Errorf("mcprobe: implausible packet length %d", n)
	}
	buf := make([]byte, n)
	if _, err = io.ReadFull(c.r, buf); err != nil {
		return 0, nil, err
	}
	rd := bytes.NewReader(buf)
	if c.compressed {
		dl, err := readVarint(rd)
		if err != nil {
			return 0, nil, err
		}
		if dl > 0 {
			zr, err := zlib.NewReader(rd)
			if err != nil {
				return 0, nil, err
			}
			raw, err := io.ReadAll(io.LimitReader(zr, 1<<25))
			if err != nil {
				return 0, nil, err
			}
			rd = bytes.NewReader(raw)
		}
	}
	id, err = readVarint(rd)
	if err != nil {
		return 0, nil, err
	}
	payload, _ = io.ReadAll(rd)
	return id, payload, nil
}

func dial(addr string, timeout time.Duration) (*conn, error) {
	nc, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, err
	}
	if tc, ok := nc.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	_ = nc.SetDeadline(time.Now().Add(timeout))
	return &conn{c: nc, r: bufio.NewReader(nc)}, nil
}

func handshake(addr, vhost string, proto, next int) []byte {
	host, portStr, _ := net.SplitHostPort(addr)
	if vhost != "" {
		host = vhost
	}
	port, _ := strconv.Atoi(portStr)
	var b bytes.Buffer
	putVarint(&b, proto)
	putString(&b, host)
	_ = binary.Write(&b, binary.BigEndian, uint16(port))
	putVarint(&b, next)
	return frame(0x00, b.Bytes())
}

// Info is the parsed status response.
type Info struct {
	Version string
	Max     int
	Online  int
}

// Status performs handshake + status request and requires a well formed JSON reply with a version object.
func Status(addr string, timeout time.Duration) (Info, error) {
	c, err := dial(addr, timeout)
	if err != nil {
		return Info{}, err
	}
	defer c.c.Close()
	if _, err = c.c.Write(append(handshake(addr, "", DefaultProtocol, 1), frame(0x00, nil)...)); err != nil {
		return Info{}, err
	}
	id, p, err := c.read()
	if err != nil {
		return Info{}, err
	}
	if id != 0x00 {
		return Info{}, fmt.Errorf("mcprobe: unexpected status packet 0x%02x", id)
	}
	rd := bytes.NewReader(p)
	n, err := readVarint(rd)
	if err != nil || n > rd.Len() {
		return Info{}, errors.New("mcprobe: bad status string")
	}
	js := make([]byte, n)
	_, _ = io.ReadFull(rd, js)
	var doc struct {
		Version *struct {
			Name string `json:"name"`
		} `json:"version"`
		Players struct {
			Max    int `json:"max"`
			Online int `json:"online"`
		} `json:"players"`
	}
	if err := json.Unmarshal(js, &doc); err != nil || doc.Version == nil {
		return Info{}, errors.New("mcprobe: status reply has no version")
	}
	return Info{Version: doc.Version.Name, Max: doc.Players.Max, Online: doc.Players.Online}, nil
}

// WaitStatus polls Status until it succeeds or the context-like deadline passes; it returns the time of the first success.
func WaitStatus(addr string, deadline time.Time, interval time.Duration) (time.Time, error) {
	for {
		if _, err := Status(addr, 300*time.Millisecond); err == nil {
			return time.Now(), nil
		}
		if time.Now().After(deadline) {
			return time.Time{}, errors.New("mcprobe: server did not answer a status ping before the deadline")
		}
		time.Sleep(interval)
	}
}

// JoinResult holds the time from connect to each milestone.
type JoinResult struct {
	LoginSuccess time.Duration
	ConfigDone   time.Duration
	Play         time.Duration // first packet in the PLAY state (the join-game packet)
}

// Join logs in as an offline-mode player and returns once the server sends its first PLAY packet. vhost, when set,
// is the virtual host written into the handshake (proxy routing). hold keeps the connection open that long afterwards
// and fails if the server drops the player meanwhile.
func Join(addr, name, vhost string, proto int, timeout, hold time.Duration) (JoinResult, error) {
	var res JoinResult
	t0 := time.Now()
	c, err := dial(addr, timeout)
	if err != nil {
		return res, err
	}
	defer c.c.Close()
	sum := md5.Sum([]byte("OfflinePlayer:" + name))
	sum[6] = sum[6]&0x0f | 0x30
	sum[8] = sum[8]&0x3f | 0x80
	var login bytes.Buffer
	putString(&login, name)
	login.Write(sum[:])
	if _, err = c.c.Write(append(handshake(addr, vhost, proto, 2), frame(0x00, login.Bytes())...)); err != nil {
		return res, err
	}
	state := "login"
	for {
		id, p, err := c.read()
		if err != nil {
			return res, fmt.Errorf("mcprobe: connection lost in %s state: %w", state, err)
		}
		now := time.Since(t0)
		switch state {
		case "login":
			switch id {
			case 0x03:
				c.compressed = true
			case 0x02:
				res.LoginSuccess = now
				if err := c.send(0x03, nil); err != nil { // Login Acknowledged
					return res, err
				}
				var ci bytes.Buffer // Client Information
				putString(&ci, "en_us")
				ci.WriteByte(8)
				putVarint(&ci, 0)
				ci.WriteByte(1)
				ci.WriteByte(0x7f)
				putVarint(&ci, 1)
				ci.WriteByte(0)
				ci.WriteByte(1)
				putVarint(&ci, 0)
				if err := c.send(0x00, ci.Bytes()); err != nil {
					return res, err
				}
				state = "config"
			default:
				return res, fmt.Errorf("mcprobe: login refused or unexpected packet 0x%02x: %q", id, trunc(p))
			}
		case "config":
			switch id {
			case 0x03:
				res.ConfigDone = now
				if err := c.send(0x03, nil); err != nil {
					return res, err
				}
				state = "play"
			case 0x0e: // Clientbound Known Packs: echo, a vanilla client owns the core pack
				if err := c.send(0x07, p); err != nil {
					return res, err
				}
			case 0x04:
				if err := c.send(0x04, first(p, 8)); err != nil {
					return res, err
				}
			case 0x05:
				if err := c.send(0x05, first(p, 4)); err != nil {
					return res, err
				}
			case 0x02:
				return res, fmt.Errorf("mcprobe: disconnected during configuration: %q", trunc(p))
			}
		default:
			res.Play = now
			if hold > 0 {
				return res, c.holdOpen(hold)
			}
			return res, nil
		}
	}
}

// holdOpen reads (and answers play keep-alives is not needed within a few seconds) until d has passed; an EOF or
// error earlier means the server dropped the player.
func (c *conn) holdOpen(d time.Duration) error {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		_ = c.c.SetReadDeadline(end)
		if _, _, err := c.read(); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return nil
			}
			return fmt.Errorf("mcprobe: player dropped while held: %w", err)
		}
	}
	return nil
}

func first(b []byte, n int) []byte {
	if len(b) > n {
		return b[:n]
	}
	return b
}

func trunc(b []byte) []byte { return first(b, 120) }
