package mcprobe

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"sync"
	"time"
)

// packetIDs are the PLAY-state packet ids the long-lived client needs, per protocol version (from go.minekube.com/gate pkg/edition/java/proto/state/register.go).
type packetIDs struct {
	cbKeepAlive, sbKeepAlive, sbMovePos, sbCommand, cbStartCfg, sbAckCfg int
	// cbCfgKnownPacks is the CONFIGURATION-state clientbound Known Packs id: 0x0E up to 26.2, 0x0F from 26.3 (Gate register.go: m(0x0F, Minecraft_26_3)).
	cbCfgKnownPacks int
}

// idsFor returns the table for a protocol: 774 (1.21.11) and 775-777 (26.1, 26.2, 26.3). Movement is only known for 774 (-1 = not sent).
func idsFor(proto int) packetIDs {
	switch {
	case proto >= 777: // 26.3
		return packetIDs{cbKeepAlive: 0x2D, sbKeepAlive: 0x1C, sbMovePos: -1, sbCommand: 0x07, cbStartCfg: 0x78, sbAckCfg: 0x10, cbCfgKnownPacks: 0x0F}
	case proto >= 775: // 26.1, 26.2
		return packetIDs{cbKeepAlive: 0x2C, sbKeepAlive: 0x1C, sbMovePos: -1, sbCommand: 0x07, cbStartCfg: 0x76, sbAckCfg: 0x10, cbCfgKnownPacks: 0x0E}
	default: // 1.21.9 - 1.21.11 (773, 774)
		return packetIDs{cbKeepAlive: 0x2B, sbKeepAlive: 0x1B, sbMovePos: 0x1D, sbCommand: 0x06, cbStartCfg: 0x74, sbAckCfg: 0x0F, cbCfgKnownPacks: 0x0E}
	}
}

const (
	cbCfgKeepAlive   = 0x04
	sbCfgKeepAlive   = 0x04
	cbCfgFinish      = 0x03
	sbCfgFinish      = 0x03
	sbCfgKnownPacks  = 0x07
	cbCfgPing        = 0x05
	sbCfgPong        = 0x05
	cbCfgDisconnect  = 0x02
	maxScratchPacket = 1 << 21
)

// Client is an open, logged-in connection that stays in the PLAY state: it answers keep-alives, can move, run commands and survive server switches.
type Client struct {
	cn      *conn
	mu      sync.Mutex // serialises writes
	scratch []byte
	Name    string
	ids     packetIDs
	Proto   int

	// Result of the initial login.
	Join JoinResult

	// Counters (read after Run returns, or atomically by the caller through Snapshot).
	statMu    sync.Mutex
	KeepAlive int
	Packets   int
	Switches  []SwitchTiming
	LastErr   error
}

// SwitchTiming is the time a server switch took as seen by the client: from sending the command to the first PLAY packet of the new server.
type SwitchTiming struct {
	ToConfig time.Duration // command sent -> Start Configuration received
	ToPlay   time.Duration // command sent -> first PLAY packet after the new configuration phase
}

// Connect logs in like Join and returns the open connection at the first PLAY packet.
func Connect(addr, name, vhost string, proto int, timeout time.Duration) (*Client, error) {
	t0 := time.Now()
	c, err := dial(addr, timeout)
	if err != nil {
		return nil, err
	}
	cl := &Client{cn: c, Name: name, scratch: make([]byte, 0, 4096), ids: idsFor(proto), Proto: proto}
	sum := md5.Sum([]byte("OfflinePlayer:" + name))
	sum[6] = sum[6]&0x0f | 0x30
	sum[8] = sum[8]&0x3f | 0x80
	var login bytes.Buffer
	putString(&login, name)
	login.Write(sum[:])
	if _, err = c.c.Write(append(handshake(addr, vhost, proto, 2), frame(0x00, login.Bytes())...)); err != nil {
		c.c.Close()
		return nil, err
	}
	state := "login"
	for state != "play" {
		id, p, err := c.read()
		if err != nil {
			c.c.Close()
			return nil, fmt.Errorf("connection lost in %s state: %w", state, err)
		}
		now := time.Since(t0)
		switch state {
		case "login":
			switch id {
			case 0x03:
				c.compressed = true
			case 0x02:
				cl.Join.LoginSuccess = now
				if err := cl.sendClientInfoAfterLogin(); err != nil {
					c.c.Close()
					return nil, err
				}
				state = "config"
			default:
				c.c.Close()
				return nil, fmt.Errorf("login refused or unexpected packet 0x%02x: %q", id, trunc(p))
			}
		case "config":
			done, err := cl.handleConfig(id, p, now)
			if err != nil {
				c.c.Close()
				return nil, err
			}
			if done {
				cl.Join.ConfigDone = now
				state = "play-wait"
			}
		case "play-wait":
			_ = id
			cl.Join.Play = now
			state = "play"
		}
		if state == "play-wait" {
			// the first packet after Finish Configuration is the first PLAY packet
			id2, _, err := c.read()
			if err != nil {
				c.c.Close()
				return nil, fmt.Errorf("connection lost before PLAY: %w", err)
			}
			_ = id2
			cl.Join.Play = time.Since(t0)
			state = "play"
		}
	}
	_ = c.c.SetDeadline(time.Time{}) // the connect/login deadline must not end a long-lived session
	return cl, nil
}

func (cl *Client) sendClientInfoAfterLogin() error {
	if err := cl.send(0x03, nil); err != nil { // Login Acknowledged
		return err
	}
	var ci bytes.Buffer // Client Information
	putString(&ci, "en_us")
	ci.WriteByte(2) // view distance 2: keeps the load on the backends modest
	putVarint(&ci, 0)
	ci.WriteByte(1)
	ci.WriteByte(0x7f)
	putVarint(&ci, 1)
	ci.WriteByte(0)
	ci.WriteByte(1)
	if cl.Proto >= 768 { // particle status was added in 1.21.2
		putVarint(&ci, 0)
	}
	return cl.send(0x00, ci.Bytes())
}

func (cl *Client) send(id int, payload []byte) error {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	return cl.cn.send(id, payload)
}

// handleConfig answers one CONFIGURATION packet. done is true on Finish Configuration (already acknowledged).
func (cl *Client) handleConfig(id int, p []byte, _ time.Duration) (done bool, err error) {
	switch id {
	case cbCfgFinish:
		return true, cl.send(sbCfgFinish, nil)
	case cl.ids.cbCfgKnownPacks:
		return false, cl.send(sbCfgKnownPacks, p)
	case cbCfgKeepAlive:
		return false, cl.send(sbCfgKeepAlive, first(p, 8))
	case cbCfgPing:
		return false, cl.send(sbCfgPong, first(p, 4))
	case cbCfgDisconnect:
		return false, fmt.Errorf("disconnected during configuration: %q", trunc(p))
	}
	return false, nil
}

// readLite reads one packet without decompressing large ones: for a compressed packet (data length > 0) only the fact that it was large is reported (id -1).
func (cl *Client) readLite() (id int, payload []byte, err error) {
	c := cl.cn
	n, err := readVarint(c.r)
	if err != nil {
		return 0, nil, err
	}
	if n < 0 || n > 1<<24 {
		return 0, nil, fmt.Errorf("implausible packet length %d", n)
	}
	if n > maxScratchPacket {
		_, err = io.CopyN(io.Discard, c.r, int64(n))
		return -1, nil, err
	}
	if cap(cl.scratch) < n {
		cl.scratch = make([]byte, n, n+n/2)
	}
	buf := cl.scratch[:n]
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
			return -1, nil, nil // big packet (chunks, entity data): not decoded
		}
	}
	id, err = readVarint(rd)
	if err != nil {
		return 0, nil, err
	}
	payload, _ = io.ReadAll(rd)
	return id, payload, nil
}

// RunOptions controls what a connected client does.
type RunOptions struct {
	MoveEvery              time.Duration // send a position update this often (0 = stay still)
	StartX, StartY, StartZ float64
	Commands               <-chan string // commands to send (without the slash); a "server x" command is timed as a switch
}

// Run loops until ctx is done or the connection breaks. It returns the error that ended the session (nil when ctx ended it).
func (cl *Client) Run(ctx context.Context, o RunOptions) error {
	errc := make(chan error, 1)
	var cmdSent time.Time
	var cfgAt time.Duration
	pendingSwitch := false
	state := "play"
	var swMu sync.Mutex

	go func() {
		for {
			id, p, err := cl.readLite()
			if err != nil {
				errc <- err
				return
			}
			cl.statMu.Lock()
			cl.Packets++
			cl.statMu.Unlock()
			swMu.Lock()
			switch state {
			case "play":
				switch id {
				case cl.ids.cbKeepAlive:
					if err := cl.send(cl.ids.sbKeepAlive, first(p, 8)); err != nil {
						swMu.Unlock()
						errc <- err
						return
					}
					cl.statMu.Lock()
					cl.KeepAlive++
					cl.statMu.Unlock()
				case cl.ids.cbStartCfg:
					if pendingSwitch {
						cfgAt = time.Since(cmdSent)
					}
					if err := cl.send(cl.ids.sbAckCfg, nil); err != nil {
						swMu.Unlock()
						errc <- err
						return
					}
					state = "config"
				}
			case "config":
				done, err := cl.handleConfig(id, p, 0)
				if err != nil {
					swMu.Unlock()
					errc <- err
					return
				}
				if done {
					state = "play-first"
				}
			case "play-first":
				state = "play"
				if pendingSwitch {
					cl.statMu.Lock()
					cl.Switches = append(cl.Switches, SwitchTiming{ToConfig: cfgAt, ToPlay: time.Since(cmdSent)})
					cl.statMu.Unlock()
					pendingSwitch = false
				}
			}
			swMu.Unlock()
		}
	}()

	var tick <-chan time.Time
	if o.MoveEvery > 0 {
		t := time.NewTicker(o.MoveEvery)
		defer t.Stop()
		tick = t.C
	}
	step := 0.0
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errc:
			cl.statMu.Lock()
			cl.LastErr = err
			cl.statMu.Unlock()
			return err
		case <-tick:
			step += 0.1
			var b bytes.Buffer
			_ = binary.Write(&b, binary.BigEndian, o.StartX+3*math.Sin(step))
			_ = binary.Write(&b, binary.BigEndian, o.StartY)
			_ = binary.Write(&b, binary.BigEndian, o.StartZ+3*math.Cos(step))
			b.WriteByte(1)
			swMu.Lock()
			inPlay := state == "play"
			swMu.Unlock()
			if inPlay {
				if cl.ids.sbMovePos < 0 {
					continue
				}
				if err := cl.send(cl.ids.sbMovePos, b.Bytes()); err != nil {
					return err
				}
			}
		case cmd := <-o.Commands:
			var b bytes.Buffer
			putString(&b, cmd)
			swMu.Lock()
			if len(cmd) > 7 && cmd[:7] == "server " {
				cmdSent = time.Now()
				pendingSwitch = true
			}
			swMu.Unlock()
			if err := cl.send(cl.ids.sbCommand, b.Bytes()); err != nil {
				return err
			}
		}
	}
}

// Close closes the connection.
func (cl *Client) Close() { _ = cl.cn.c.Close() }

// Snapshot returns the counters safely while Run is active.
func (cl *Client) Snapshot() (keepAlives, packets, switches int) {
	cl.statMu.Lock()
	defer cl.statMu.Unlock()
	return cl.KeepAlive, cl.Packets, len(cl.Switches)
}
