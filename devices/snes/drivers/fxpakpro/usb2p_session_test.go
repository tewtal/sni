package fxpakpro

import (
	"bytes"
	"context"
	"sni/protos/usb2p"
	"sync"
	"testing"
	"time"

	"go.bug.st/serial"
)

// fakePort is an in-memory serial.Port for offline USB2P session tests. Reads
// drain rxbuf (the canned device responses); when rxbuf is empty Read blocks
// until more bytes are pushed or the port is closed, modeling a real serial port
// (which times out / stays open) rather than returning EOF — required because
// the always-on pump reads continuously. Writes accumulate in txbuf.
type fakePort struct {
	mu      sync.Mutex
	cond    *sync.Cond
	rxbuf   *bytes.Buffer
	txbuf   bytes.Buffer
	closed  bool
	onWrite func(p *fakePort, written []byte)
}

func newFakePort(initial []byte) *fakePort {
	p := &fakePort{rxbuf: bytes.NewBuffer(initial)}
	p.cond = sync.NewCond(&p.mu)
	return p
}

// push appends device-to-host bytes and wakes any blocked Read.
func (p *fakePort) push(b []byte) {
	p.mu.Lock()
	p.rxbuf.Write(b)
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *fakePort) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.rxbuf.Len() == 0 && !p.closed {
		p.cond.Wait()
	}
	if p.closed && p.rxbuf.Len() == 0 {
		return 0, context.Canceled
	}
	return p.rxbuf.Read(b)
}
func (p *fakePort) Write(b []byte) (int, error) {
	p.mu.Lock()
	n, err := p.txbuf.Write(b)
	cb := p.onWrite
	p.mu.Unlock()
	if cb != nil {
		cb(p, b)
	}
	return n, err
}
func (p *fakePort) txBytes() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.txbuf.Bytes()...)
}
func (p *fakePort) SetMode(*serial.Mode) error { return nil }
func (p *fakePort) Drain() error               { return nil }
func (p *fakePort) ResetInputBuffer() error    { return nil }
func (p *fakePort) ResetOutputBuffer() error   { return nil }
func (p *fakePort) SetDTR(bool) error          { return nil }
func (p *fakePort) SetRTS(bool) error          { return nil }
func (p *fakePort) GetModemStatusBits() (*serial.ModemStatusBits, error) {
	return &serial.ModemStatusBits{}, nil
}
func (p *fakePort) SetReadTimeout(time.Duration) error { return nil }
func (p *fakePort) Break(time.Duration) error          { return nil }
func (p *fakePort) Close() error {
	p.mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.mu.Unlock()
	return nil
}

// newPumpedDevice builds a USB2P device backed by a fakePort with the always-on
// pump started, registering pump shutdown for test cleanup. Responses must be
// produced from an onWrite responder that echoes the request's TxnID (not
// preloaded into rxbuf), so they are only pushed after the op has claimed the
// txn on the pump — otherwise the pump reads and drops them as stray frames.
func newPumpedDevice(t *testing.T, caps usb2p.HelloInfo, port *fakePort) *Device {
	t.Helper()
	d := &Device{f: port, usb2pMode: true, usb2pCaps: caps}
	d.startPump()
	t.Cleanup(d.stopPump)
	return d
}

// respondRSP returns an onWrite responder that replies to a REQ with the given
// opcode by pushing an RSP carrying payload and echoing the request's txn id.
func respondRSP(opcode uint8, status uint8, payload []byte) func(p *fakePort, written []byte) {
	return func(p *fakePort, written []byte) {
		h, _, _, err := usb2p.Decode(written)
		if err != nil || h.Type != usb2p.TypeREQ || h.Opcode != opcode {
			return
		}
		p.push(usb2p.Encode(usb2p.Header{
			Type: usb2p.TypeRSP, Opcode: opcode, Status: status, TxnID: h.TxnID,
		}, payload))
	}
}

func TestUSB2PRequest_INFO(t *testing.T) {
	payload := make([]byte, usb2p.InfoPayloadLen)
	copy(payload[usb2p.InfoCurrentRomOffset:], "/games/zelda.sfc\x00")
	copy(payload[usb2p.InfoVersionOffset:], "1.11.0\x00")
	copy(payload[usb2p.InfoDeviceNameOffset:], "FXPAKPRO\x00")

	port := newFakePort(nil)
	port.onWrite = respondRSP(usb2p.OpINFO, usb2p.StatusOK, payload)
	d := newPumpedDevice(t, usb2p.HelloInfo{}, port)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	info, err := d.usb2pInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.DeviceName != "FXPAKPRO" || info.Version != "1.11.0" || info.CurrentROM != "/games/zelda.sfc" {
		t.Errorf("info = %+v", info)
	}

	// The request frame written should be a valid INFO REQ.
	h, _, _, err := usb2p.Decode(d.f.(*fakePort).txBytes())
	if err != nil {
		t.Fatalf("decode written request: %v", err)
	}
	if h.Type != usb2p.TypeREQ || h.Opcode != usb2p.OpINFO {
		t.Errorf("written request header = %+v", h)
	}
}

func TestUSB2PRequest_NAK(t *testing.T) {
	port := newFakePort(nil)
	port.onWrite = func(p *fakePort, written []byte) {
		h, _, _, err := usb2p.Decode(written)
		if err != nil || h.Type != usb2p.TypeREQ || h.Opcode != usb2p.OpINFO {
			return
		}
		p.push(usb2p.Encode(usb2p.Header{
			Type: usb2p.TypeNAK, Opcode: usb2p.OpINFO, Status: usb2p.StatusEUNSUPPORTED, TxnID: h.TxnID,
		}, nil))
	}
	d := newPumpedDevice(t, usb2p.HelloInfo{}, port)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	if _, err := d.usb2pInfo(ctx); err == nil {
		t.Fatal("expected error on NAK response")
	}
}

func TestUSB2PHello(t *testing.T) {
	p := make([]byte, usb2p.HelloPayloadLen)
	p[usb2p.HelloMinVersionOffset] = 1
	p[usb2p.HelloMaxVersionOffset] = 3
	p[usb2p.HelloMaxWatchesOffset] = 8
	p[usb2p.HelloMaxSegmentsOffset] = 8
	p[usb2p.HelloMaxTXDATPayloadOffset] = 0x00
	p[usb2p.HelloMaxTXDATPayloadOffset+1] = 0x04 // 0x400 LE

	port := newFakePort(nil)
	port.onWrite = respondRSP(usb2p.OpHELLO, usb2p.StatusOK, p)
	d := newPumpedDevice(t, usb2p.HelloInfo{}, port)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	hello, err := d.usb2pHello(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !hello.SupportsVersion() || hello.MaxWatches != 8 || hello.MaxSegments != 8 {
		t.Errorf("hello = %+v", hello)
	}
}
