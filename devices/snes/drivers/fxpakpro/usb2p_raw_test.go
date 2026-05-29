package fxpakpro

import (
	"context"
	"sni/protos/usb2p"
	"sync"
	"testing"
	"time"
)

// rawSinkRecorder collects frames and errors delivered to a raw session.
type rawSinkRecorder struct {
	mu     sync.Mutex
	frames [][]byte
	errs   []string
}

func (r *rawSinkRecorder) Frame(frame []byte) error {
	r.mu.Lock()
	r.frames = append(r.frames, append([]byte(nil), frame...))
	r.mu.Unlock()
	return nil
}
func (r *rawSinkRecorder) Error(message string) error {
	r.mu.Lock()
	r.errs = append(r.errs, message)
	r.mu.Unlock()
	return nil
}
func (r *rawSinkRecorder) frameCount() int { r.mu.Lock(); defer r.mu.Unlock(); return len(r.frames) }
func (r *rawSinkRecorder) errCount() int   { r.mu.Lock(); defer r.mu.Unlock(); return len(r.errs) }

func TestRawSessionTxnRemapRoundTrip(t *testing.T) {
	port := newFakePort(nil)

	const clientTxn = 0x99
	var sawSessionTxn uint32

	// When the device receives the rewritten READ REQ, reply RSP(len=2)+DAT(LAST)
	// under the SAME (session) txn id the device saw.
	port.onWrite = func(p *fakePort, written []byte) {
		h, _, _, err := usb2p.Decode(written)
		if err != nil || h.Opcode != usb2p.OpREAD || h.Type != usb2p.TypeREQ {
			return
		}
		sawSessionTxn = h.TxnID
		p.push(usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpREAD, TxnID: h.TxnID}, u64le(2)))
		p.push(usb2p.DATFrame(usb2p.OpREAD, usb2p.SpaceSNES, h.TxnID, 1, []byte{0xAB, 0xCD}, true))
	}

	d := newPumpedDevice(t, usb2p.HelloInfo{MaxTXDATPayload: 0x400}, port)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	incoming := make(chan []byte, 4)
	sink := &rawSinkRecorder{}
	var protocol string
	done := make(chan error, 1)
	go func() {
		done <- d.RawFrame(ctx, func(p string, _ map[string]uint32) error {
			protocol = p
			return nil
		}, incoming, sink)
	}()

	// Submit a client READ REQ with the client's own txn id.
	req, _ := usb2p.ReadRequest(usb2p.SpaceSNES, []usb2p.Segment{{Offset: 0xF50000, Length: 2}}, clientTxn)
	incoming <- req

	// Expect RSP + DAT delivered back (2 frames), with the client txn restored.
	waitFor(t, func() bool { return sink.frameCount() >= 2 })

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if protocol != "usb2p" {
		t.Errorf("onOpen protocol = %q", protocol)
	}
	if sawSessionTxn == clientTxn {
		t.Errorf("device saw client txn %#x un-remapped", sawSessionTxn)
	}
	for i, fr := range sink.frames[:2] {
		h, _, _, err := usb2p.Decode(fr)
		if err != nil {
			t.Fatalf("frame %d decode: %v", i, err)
		}
		if h.TxnID != clientTxn {
			t.Errorf("frame %d txn = %#x, want client txn %#x (not restored)", i, h.TxnID, clientTxn)
		}
	}
}

func TestRawSessionTxnRemapStableAcrossWriteFrames(t *testing.T) {
	port := newFakePort(nil)

	const clientTxn = 0x77
	var mu sync.Mutex
	var deviceTxns []uint32
	var deviceTypes []uint8

	// A client WRITE transaction arrives as REQ followed by DAT...LAST. The
	// device must see one stable remapped txn id across that whole send phase.
	port.onWrite = func(p *fakePort, written []byte) {
		for len(written) >= usb2p.HeaderWireLen {
			h, payload, n, err := usb2p.Decode(written)
			if err != nil {
				return
			}
			mu.Lock()
			deviceTxns = append(deviceTxns, h.TxnID)
			deviceTypes = append(deviceTypes, h.Type)
			mu.Unlock()
			if h.Type == usb2p.TypeDAT && h.Flags&usb2p.FlagLAST != 0 {
				p.push(usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpWRITE, TxnID: h.TxnID}, u64le(uint64(len(payload)))))
			}
			written = written[n:]
		}
	}

	d := newPumpedDevice(t, usb2p.HelloInfo{MaxTXDATPayload: 0x400}, port)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	incoming := make(chan []byte, 4)
	sink := &rawSinkRecorder{}
	go func() { _ = d.RawFrame(ctx, nil, incoming, sink) }()

	req, err := usb2p.WriteRequest(usb2p.SpaceSNES, []usb2p.Segment{{Offset: 0xF50000, Length: 3}}, clientTxn)
	if err != nil {
		t.Fatal(err)
	}
	incoming <- req
	incoming <- usb2p.DATFrame(usb2p.OpWRITE, usb2p.SpaceSNES, clientTxn, 1, []byte{0x01, 0x02, 0x03}, true)

	waitFor(t, func() bool { return sink.frameCount() >= 1 })

	mu.Lock()
	if len(deviceTxns) < 2 {
		mu.Unlock()
		t.Fatalf("device saw %d frames, want at least REQ+DAT", len(deviceTxns))
	}
	reqTxn, datTxn := deviceTxns[0], deviceTxns[1]
	reqType, datType := deviceTypes[0], deviceTypes[1]
	mu.Unlock()

	if reqType != usb2p.TypeREQ || datType != usb2p.TypeDAT {
		t.Fatalf("device frame types = [%d %d], want [REQ DAT]", reqType, datType)
	}
	if reqTxn == clientTxn || datTxn == clientTxn {
		t.Fatalf("device saw client txn %#x un-remapped", clientTxn)
	}
	if reqTxn != datTxn {
		t.Fatalf("device saw unstable remap across write frames: REQ txn %#x, DAT txn %#x", reqTxn, datTxn)
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	h, _, _, err := usb2p.Decode(sink.frames[0])
	if err != nil {
		t.Fatalf("response decode: %v", err)
	}
	if h.TxnID != clientTxn {
		t.Errorf("response txn = %#x, want client txn %#x", h.TxnID, clientTxn)
	}
	if h.Opcode != usb2p.OpWRITE {
		t.Errorf("response opcode = %#x, want WRITE", h.Opcode)
	}
}

func TestRawSessionReadDirReleasesTxnWithoutLastFlag(t *testing.T) {
	port := newFakePort(nil)

	batch := dirEntryBytes(0, usb2p.AttrARC, 5, "a.sfc")

	port.onWrite = func(p *fakePort, written []byte) {
		for len(written) >= usb2p.HeaderWireLen {
			h, _, n, err := usb2p.Decode(written)
			if err != nil {
				return
			}
			switch h.Opcode {
			case usb2p.OpREADDIR:
				p.push(usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpREADDIR, TxnID: h.TxnID}, u32le(uint32(len(batch)))))
				p.push(usb2p.DATFrame(usb2p.OpREADDIR, usb2p.SpaceFILE, h.TxnID, 1, batch, false))
			case usb2p.OpINFO:
				p.push(usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpINFO, TxnID: h.TxnID}, make([]byte, usb2p.InfoPayloadLen)))
			}
			written = written[n:]
		}
	}

	d := newPumpedDevice(t, usb2p.HelloInfo{MaxTXDATPayload: 0x400}, port)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	incoming := make(chan []byte, 4)
	sink := &rawSinkRecorder{}
	go func() { _ = d.RawFrame(ctx, nil, incoming, sink) }()

	incoming <- usb2p.ReadDirRequest(3, usb2p.MaxTXDATPayload, 0x1001)
	waitFor(t, func() bool { return sink.frameCount() >= 2 })

	incoming <- usb2p.InfoRequest(0x1002)
	waitFor(t, func() bool { return sink.frameCount() >= 3 || sink.errCount() >= 1 })

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.errs) != 0 {
		t.Fatalf("sink errors = %v, want none", sink.errs)
	}

	h, _, _, err := usb2p.Decode(sink.frames[2])
	if err != nil {
		t.Fatalf("second response decode: %v", err)
	}
	if h.Opcode != usb2p.OpINFO {
		t.Fatalf("second response opcode = %#x, want INFO", h.Opcode)
	}
	if h.TxnID != 0x1002 {
		t.Fatalf("second response txn = %#x, want client txn %#x", h.TxnID, uint32(0x1002))
	}
}

func TestRawSessionQueuesConcurrentClients(t *testing.T) {
	port := newFakePort(nil)

	var mu sync.Mutex
	busy := false
	busyNaks := 0

	port.onWrite = func(p *fakePort, written []byte) {
		for len(written) >= usb2p.HeaderWireLen {
			h, _, n, err := usb2p.Decode(written)
			if err != nil {
				return
			}
			if h.Type == usb2p.TypeREQ {
				mu.Lock()
				if busy {
					busyNaks++
					mu.Unlock()
					p.push(usb2p.Encode(usb2p.Header{Type: usb2p.TypeNAK, Opcode: h.Opcode, Status: usb2p.StatusEBUSY, TxnID: h.TxnID}, nil))
				} else {
					busy = true
					mu.Unlock()
					go func(txnID uint32, opcode uint8) {
						time.Sleep(20 * time.Millisecond)
						mu.Lock()
						busy = false
						mu.Unlock()
						p.push(usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: opcode, TxnID: txnID}, nil))
					}(h.TxnID, h.Opcode)
				}
			}
			written = written[n:]
		}
	}

	d := newPumpedDevice(t, usb2p.HelloInfo{}, port)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	incomingA := make(chan []byte, 1)
	incomingB := make(chan []byte, 1)
	sinkA := &rawSinkRecorder{}
	sinkB := &rawSinkRecorder{}

	go func() { _ = d.RawFrame(ctx, nil, incomingA, sinkA) }()
	go func() { _ = d.RawFrame(ctx, nil, incomingB, sinkB) }()

	incomingA <- usb2p.InfoRequest(0x1111)
	incomingB <- usb2p.InfoRequest(0x2222)

	waitFor(t, func() bool { return sinkA.frameCount() >= 1 && sinkB.frameCount() >= 1 })

	mu.Lock()
	if busyNaks != 0 {
		mu.Unlock()
		t.Fatalf("device saw %d overlapping request(s) and returned EBUSY", busyNaks)
	}
	mu.Unlock()

	for name, tc := range map[string]struct {
		sink    *rawSinkRecorder
		wantTxn uint32
	}{
		"A": {sink: sinkA, wantTxn: 0x1111},
		"B": {sink: sinkB, wantTxn: 0x2222},
	} {
		tc.sink.mu.Lock()
		if len(tc.sink.errs) != 0 {
			tc.sink.mu.Unlock()
			t.Fatalf("sink %s errors = %v, want none", name, tc.sink.errs)
		}
		fr := append([]byte(nil), tc.sink.frames[0]...)
		tc.sink.mu.Unlock()

		h, _, _, err := usb2p.Decode(fr)
		if err != nil {
			t.Fatalf("sink %s decode: %v", name, err)
		}
		if h.Type != usb2p.TypeRSP || h.Status != usb2p.StatusOK {
			t.Fatalf("sink %s response header = %+v, want OK RSP", name, h)
		}
		if h.TxnID != tc.wantTxn {
			t.Fatalf("sink %s txn = %#x, want client txn %#x", name, h.TxnID, tc.wantTxn)
		}
	}
}

func TestRawSessionEventDelivery(t *testing.T) {
	port := newFakePort(nil)
	d := newPumpedDevice(t, usb2p.HelloInfo{}, port)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	incoming := make(chan []byte)
	sink := &rawSinkRecorder{}
	go func() { _ = d.RawFrame(ctx, nil, incoming, sink) }()

	// Push an unsolicited EVENT; the raw client should receive it.
	time.Sleep(20 * time.Millisecond)
	port.push(usb2p.Encode(usb2p.Header{Type: usb2p.TypeEVENT}, []byte{0xEE, 0xFF}))

	waitFor(t, func() bool { return sink.frameCount() >= 1 })
	sink.mu.Lock()
	h, _, _, _ := usb2p.Decode(sink.frames[0])
	sink.mu.Unlock()
	if h.Type != usb2p.TypeEVENT {
		t.Errorf("delivered frame type = %d, want EVENT", h.Type)
	}
}

func TestRawSessionSafetyGate(t *testing.T) {
	port := newFakePort(nil)
	d := newPumpedDevice(t, usb2p.HelloInfo{MaxWatches: 8}, port)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// A second EVENT subscriber makes the device "shared", so disruptive frames
	// are gated.
	_, unsub := d.pump().subscribe(nil)
	defer unsub()

	incoming := make(chan []byte, 2)
	sink := &rawSinkRecorder{}
	go func() { _ = d.RawFrame(ctx, nil, incoming, sink) }()

	// WATCH_CLEAR must be rejected (frame-level error) while shared, and must not
	// be written to the device.
	incoming <- usb2p.WatchClearRequest(0x1234)

	waitFor(t, func() bool { return sink.errCount() >= 1 })

	if containsOpcode(port.txBytes(), usb2p.OpWATCH_CLEAR) {
		t.Error("WATCH_CLEAR was written to the device despite safety gate")
	}
}
