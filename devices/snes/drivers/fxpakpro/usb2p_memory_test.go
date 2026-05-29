package fxpakpro

import (
	"bytes"
	"context"
	"sni/protos/usb2p"
	"testing"
	"time"
)

// readResponder replies to a READ REQ with RSP(total) then the given DAT frames,
// echoing the request's remapped txn id so the pump routes them correctly.
func readResponder(total uint64, dats func(txn uint32) []byte) func(p *fakePort, written []byte) {
	return func(p *fakePort, written []byte) {
		h, _, _, err := usb2p.Decode(written)
		if err != nil || h.Type != usb2p.TypeREQ || h.Opcode != usb2p.OpREAD {
			return
		}
		rsp := usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpREAD, TxnID: h.TxnID}, u64le(total))
		p.push(concat(rsp, dats(h.TxnID)))
	}
}

func TestUSB2PRead_Reassembly(t *testing.T) {
	// Device returns RSP(total=10) then two DAT chunks (6 + 4, LAST).
	port := newFakePort(nil)
	port.onWrite = readResponder(10, func(txn uint32) []byte {
		dat1 := usb2p.DATFrame(usb2p.OpREAD, usb2p.SpaceSNES, txn, 1, []byte{1, 2, 3, 4, 5, 6}, false)
		dat2 := usb2p.DATFrame(usb2p.OpREAD, usb2p.SpaceSNES, txn, 2, []byte{7, 8, 9, 10}, true)
		return concat(dat1, dat2)
	})

	d := newPumpedDevice(t, usb2p.HelloInfo{}, port)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	dst := make([]byte, 10)
	if err := d.usb2pRead(ctx, usb2p.SpaceSNES, 0xF50000, 10, dst); err != nil {
		t.Fatal(err)
	}
	want := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	if !bytes.Equal(dst, want) {
		t.Errorf("read data = %v, want %v", dst, want)
	}

	// The request frame should be a READ REQ for SNES space, offset 0xF50000.
	h, payload, _, err := usb2p.Decode(d.f.(*fakePort).txBytes())
	if err != nil {
		t.Fatal(err)
	}
	if h.Type != usb2p.TypeREQ || h.Opcode != usb2p.OpREAD || h.Space != usb2p.SpaceSNES {
		t.Errorf("req header = %+v", h)
	}
	// rw descriptor: 1 segment, offset 0xF50000, length 10.
	if len(payload) != 4+16 {
		t.Fatalf("descriptor length = %d", len(payload))
	}
}

func TestUSB2PReadSegments_Scatter(t *testing.T) {
	// Two segments (3 + 2 bytes) returned as RSP(total=5) then DAT(LAST) with the
	// bytes concatenated in segment order.
	port := newFakePort(nil)
	port.onWrite = readResponder(5, func(txn uint32) []byte {
		return usb2p.DATFrame(usb2p.OpREAD, usb2p.SpaceSNES, txn, 1, []byte{1, 2, 3, 4, 5}, true)
	})

	d := newPumpedDevice(t, usb2p.HelloInfo{}, port)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	d0 := make([]byte, 3)
	d1 := make([]byte, 2)
	segs := []usb2p.Segment{{Offset: 0x100, Length: 3}, {Offset: 0x200, Length: 2}}
	if err := d.usb2pReadSegments(ctx, usb2p.SpaceSNES, segs, [][]byte{d0, d1}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(d0, []byte{1, 2, 3}) || !bytes.Equal(d1, []byte{4, 5}) {
		t.Errorf("scatter split wrong: d0=%v d1=%v", d0, d1)
	}

	// The request should be a single READ REQ with a 2-segment descriptor.
	h, payload, _, err := usb2p.Decode(d.f.(*fakePort).txBytes())
	if err != nil {
		t.Fatal(err)
	}
	if h.Type != usb2p.TypeREQ || h.Opcode != usb2p.OpREAD {
		t.Errorf("req header = %+v", h)
	}
	if len(payload) != 4+2*16 { // descriptor header + 2 segments
		t.Errorf("descriptor length = %d, want %d", len(payload), 4+2*16)
	}
}

func TestUSB2PReadSegments_SplitAcrossDATs(t *testing.T) {
	// Segment bytes split across two DAT frames at a non-segment boundary.
	port := newFakePort(nil)
	port.onWrite = readResponder(6, func(txn uint32) []byte {
		dat1 := usb2p.DATFrame(usb2p.OpREAD, usb2p.SpaceSNES, txn, 1, []byte{1, 2, 3, 4}, false)
		dat2 := usb2p.DATFrame(usb2p.OpREAD, usb2p.SpaceSNES, txn, 2, []byte{5, 6}, true)
		return concat(dat1, dat2)
	})

	d := newPumpedDevice(t, usb2p.HelloInfo{}, port)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	d0 := make([]byte, 2)
	d1 := make([]byte, 4)
	segs := []usb2p.Segment{{Offset: 0x100, Length: 2}, {Offset: 0x200, Length: 4}}
	if err := d.usb2pReadSegments(ctx, usb2p.SpaceSNES, segs, [][]byte{d0, d1}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(d0, []byte{1, 2}) || !bytes.Equal(d1, []byte{3, 4, 5, 6}) {
		t.Errorf("split-across-DAT wrong: d0=%v d1=%v", d0, d1)
	}
}

func TestUSB2PWrite_DATStream(t *testing.T) {
	// Device returns RSP(written=8) when it sees the WRITE REQ.
	port := newFakePort(nil)
	port.onWrite = func(p *fakePort, written []byte) {
		h, _, _, err := usb2p.Decode(written)
		if err != nil || h.Type != usb2p.TypeREQ || h.Opcode != usb2p.OpWRITE {
			return
		}
		p.push(usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpWRITE, TxnID: h.TxnID}, u64le(8)))
	}

	d := newPumpedDevice(t, usb2p.HelloInfo{MaxTXDATPayload: 0x400}, port)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	data := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	if err := d.usb2pWrite(ctx, usb2p.SpaceSNES, 0x1000, data); err != nil {
		t.Fatal(err)
	}

	// Written stream should be REQ then one DAT (8 bytes <= 0x400) with LAST.
	tx := d.f.(*fakePort).txBytes()
	h, _, n, err := usb2p.Decode(tx)
	if err != nil {
		t.Fatal(err)
	}
	if h.Type != usb2p.TypeREQ || h.Opcode != usb2p.OpWRITE {
		t.Errorf("req header = %+v", h)
	}
	dh, dp, _, err := usb2p.Decode(tx[n:])
	if err != nil {
		t.Fatal(err)
	}
	if dh.Type != usb2p.TypeDAT || dh.Flags&usb2p.FlagLAST == 0 {
		t.Errorf("dat header = %+v", dh)
	}
	if !bytes.Equal(dp, data) {
		t.Errorf("dat payload = %v, want %v", dp, data)
	}
}

func TestUSB2PPakSpace(t *testing.T) {
	if sp, off := usb2pPakSpace(0xF50000); sp != usb2p.SpaceSNES || off != 0xF50000 {
		t.Errorf("SNES: got space=%d off=%#x", sp, off)
	}
	if sp, off := usb2pPakSpace(0x01_002C00); sp != usb2p.SpaceCMD || off != 0x2C00 {
		t.Errorf("CMD: got space=%d off=%#x", sp, off)
	}
}

func u64le(v uint64) []byte {
	b := make([]byte, 8)
	for i := 0; i < 8; i++ {
		b[i] = byte(v >> (8 * i))
	}
	return b
}

func concat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}
