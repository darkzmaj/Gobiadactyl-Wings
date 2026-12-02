package mcprobe

import (
	"bufio"
	"bytes"
	"net"
	"testing"
	"time"
)

// fakeServer speaks just enough of the protocol: status, and login -> compression -> configuration -> first PLAY packet.
type fakeServer struct {
	ln         net.Listener
	rejectName string
}

func newFake(t *testing.T) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeServer{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeServer) addr() string { return f.ln.Addr().String() }

func (f *fakeServer) serve(nc net.Conn) {
	defer nc.Close()
	c := &conn{c: nc, r: bufio.NewReader(nc)}
	id, p, err := c.read()
	if err != nil || id != 0x00 {
		return
	}
	rd := bytes.NewReader(p)
	_, _ = readVarint(rd)
	n, _ := readVarint(rd)
	rd.Seek(int64(n)+2, 1) // host + port
	next, _ := readVarint(rd)
	if next == 1 {
		_, _, _ = c.read() // status request
		js := `{"version":{"name":"Fake 1.21.11","protocol":774},"players":{"max":20,"online":0}}`
		var b bytes.Buffer
		putString(&b, js)
		_, _ = nc.Write(frame(0x00, b.Bytes()))
		return
	}
	_, lp, err := c.read() // login start
	if err != nil {
		return
	}
	if f.rejectName != "" && bytes.Contains(lp, []byte(f.rejectName)) {
		var b bytes.Buffer
		putString(&b, `{"text":"banned"}`)
		_, _ = nc.Write(frame(0x00, b.Bytes()))
		return
	}
	var th bytes.Buffer
	putVarint(&th, 256)
	_, _ = nc.Write(frame(0x03, th.Bytes())) // Set Compression
	c.compressed = true
	_ = c.send(0x02, make([]byte, 20)) // Login Success
	if id, _, err = c.read(); err != nil || id != 0x03 {
		return
	}
	if id, _, err = c.read(); err != nil || id != 0x00 { // client information
		return
	}
	var kp bytes.Buffer
	putVarint(&kp, 0)
	_ = c.send(0x0e, kp.Bytes()) // known packs
	if id, _, err = c.read(); err != nil || id != 0x07 {
		return
	}
	_ = c.send(0x03, nil) // finish configuration
	if id, _, err = c.read(); err != nil || id != 0x03 {
		return
	}
	_ = c.send(0x2b, []byte("join game")) // first PLAY packet
	time.Sleep(200 * time.Millisecond)
}

func TestStatus(t *testing.T) {
	f := newFake(t)
	info, err := Status(f.addr(), time.Second)
	if err != nil || info.Version != "Fake 1.21.11" || info.Max != 20 {
		t.Fatalf("Status: %+v %v", info, err)
	}
}

func TestStatusRejectsGarbage(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		c, _ := ln.Accept()
		_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\n\r\nnot minecraft"))
		c.Close()
	}()
	if _, err := Status(ln.Addr().String(), time.Second); err == nil {
		t.Fatal("a non-Minecraft listener must not count as ready")
	}
}

func TestStatusClosedPort(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	if _, err := Status(addr, 200*time.Millisecond); err == nil {
		t.Fatal("closed port must fail")
	}
	if _, err := WaitStatus(addr, time.Now().Add(150*time.Millisecond), 10*time.Millisecond); err == nil {
		t.Fatal("WaitStatus must give up at its deadline")
	}
}

func TestJoinReachesPlay(t *testing.T) {
	f := newFake(t)
	r, err := Join(f.addr(), "tester", "m1.pool.test", DefaultProtocol, 2*time.Second, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if r.LoginSuccess <= 0 || r.ConfigDone < r.LoginSuccess || r.Play < r.ConfigDone {
		t.Fatalf("milestones out of order: %+v", r)
	}
}

func TestJoinRefusedLogin(t *testing.T) {
	f := newFake(t)
	f.rejectName = "badguy"
	if _, err := Join(f.addr(), "badguy", "", DefaultProtocol, time.Second, 0); err == nil {
		t.Fatal("a refused login must be an error, not a success")
	}
}

func TestVarintRoundTrip(t *testing.T) {
	for _, v := range []int{0, 1, 127, 128, 255, 25565, 2097151, 2147483647} {
		var b bytes.Buffer
		putVarint(&b, v)
		got, err := readVarint(bufio.NewReader(&b))
		if err != nil || got != v {
			t.Errorf("varint %d -> %d (%v)", v, got, err)
		}
	}
}

// The Known Packs id moved from 0x0E to 0x0F in protocol 777 (26.3): Gate's registry says so (pkg/edition/java/proto/state/register.go) and the real
// PumpkinMC 0.2.0+26.3 binary sends it there. A client answering only 0x0E hangs in the configuration state against a 26.3 server (Phase 9 audit).
func TestKnownPacksIDPerProtocol(t *testing.T) {
	for proto, want := range map[int]int{773: 0x0E, 774: 0x0E, 775: 0x0E, 776: 0x0E, 777: 0x0F} {
		if got := idsFor(proto).cbCfgKnownPacks; got != want {
			t.Errorf("protocol %d: Known Packs id 0x%02X, want 0x%02X", proto, got, want)
		}
	}
}
