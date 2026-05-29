package fxpakpro

import (
	"bytes"
	"context"
	"sni/protos/sni"
	"sni/protos/usb2p"
	"testing"
	"time"
)

// fsResponder replies to each written REQ with a canned response keyed by
// opcode, echoing the request's (already-remapped) txn id. This models real
// request/response timing so the pump routes each reply to its claimed txn.
func fsResponder(reply map[uint8]func(txnID uint32) []byte) func(p *fakePort, written []byte) {
	return func(p *fakePort, written []byte) {
		// A single write may carry coalesced frames (e.g. WRITE REQ+DAT); reply to
		// the REQ.
		for len(written) >= usb2p.HeaderWireLen {
			h, _, n, err := usb2p.Decode(written)
			if err != nil {
				return
			}
			if h.Type == usb2p.TypeREQ {
				if fn := reply[h.Opcode]; fn != nil {
					p.push(fn(h.TxnID))
				}
			}
			written = written[n:]
		}
	}
}

func TestUSB2PListFiles(t *testing.T) {
	batch := append(dirEntryBytes(0, usb2p.AttrARC, 5, "a.sfc"), dirEntryBytes(1, usb2p.AttrDIR, 0, "sub")...)
	port := newFakePort(nil)
	port.onWrite = fsResponder(map[uint8]func(uint32) []byte{
		usb2p.OpOPENDIR: func(txn uint32) []byte {
			return usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpOPENDIR, TxnID: txn}, u32le(3))
		},
		usb2p.OpREADDIR: func(txn uint32) []byte {
			rsp := usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpREADDIR, TxnID: txn}, u32le(uint32(len(batch))))
			dat := usb2p.DATFrame(usb2p.OpREADDIR, usb2p.SpaceFILE, txn, 1, batch, true)
			return concat(rsp, dat)
		},
		usb2p.OpCLOSEDIR: func(txn uint32) []byte {
			return usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpCLOSEDIR, TxnID: txn}, nil)
		},
	})

	d := newPumpedDevice(t, usb2p.HelloInfo{}, port)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	entries, err := d.usb2pListFiles(ctx, "/menu")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries: %+v", len(entries), entries)
	}
	if entries[0].Name != "a.sfc" || entries[0].Type != sni.DirEntryType_File {
		t.Errorf("entry0 = %+v", entries[0])
	}
	if entries[1].Name != "sub" || entries[1].Type != sni.DirEntryType_Directory {
		t.Errorf("entry1 = %+v", entries[1])
	}
}

func TestUSB2PGetFile(t *testing.T) {
	data := []byte("hello world file contents")
	port := newFakePort(nil)
	port.onWrite = fsResponder(map[uint8]func(uint32) []byte{
		usb2p.OpFOPEN: func(txn uint32) []byte {
			return usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpFOPEN, TxnID: txn}, fopenPayload(7, uint64(len(data))))
		},
		usb2p.OpFREAD: func(txn uint32) []byte {
			rsp := usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpFREAD, TxnID: txn}, u64le(uint64(len(data))))
			dat := usb2p.DATFrame(usb2p.OpFREAD, usb2p.SpaceFILE, txn, 1, data, true)
			return concat(rsp, dat)
		},
		usb2p.OpFCLOSE: func(txn uint32) []byte {
			return usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpFCLOSE, TxnID: txn}, nil)
		},
	})

	d := newPumpedDevice(t, usb2p.HelloInfo{}, port)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	var out bytes.Buffer
	var reportedSize uint32
	n, err := d.usb2pGetFile(ctx, "/foo.bin", &out, func(s uint32) { reportedSize = s }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n != uint32(len(data)) || reportedSize != uint32(len(data)) {
		t.Errorf("n=%d reportedSize=%d want %d", n, reportedSize, len(data))
	}
	if !bytes.Equal(out.Bytes(), data) {
		t.Errorf("got %q want %q", out.Bytes(), data)
	}
}

func TestUSB2PPutFile(t *testing.T) {
	data := []byte("write me to a file")
	emptyRsp := func(op uint8) func(uint32) []byte {
		return func(txn uint32) []byte {
			return usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: op, TxnID: txn}, nil)
		}
	}
	port := newFakePort(nil)
	port.onWrite = fsResponder(map[uint8]func(uint32) []byte{
		usb2p.OpFOPEN: func(txn uint32) []byte {
			return usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpFOPEN, TxnID: txn}, fopenPayload(7, 0))
		},
		usb2p.OpFWRITE: emptyRsp(usb2p.OpFWRITE),
		usb2p.OpFSYNC:  emptyRsp(usb2p.OpFSYNC),
		usb2p.OpFCLOSE: emptyRsp(usb2p.OpFCLOSE),
	})

	d := newPumpedDevice(t, usb2p.HelloInfo{}, port)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	n, err := d.usb2pPutFile(ctx, "/foo.bin", uint32(len(data)), bytes.NewReader(data), nil)
	if err != nil {
		t.Fatal(err)
	}
	if n != uint32(len(data)) {
		t.Errorf("wrote %d, want %d", n, len(data))
	}
}

// helpers

func u32le(v uint32) []byte {
	return []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
}

func fopenPayload(handle uint32, size uint64) []byte {
	b := make([]byte, usb2p.FopenRspLen)
	copy(b[0:], u32le(handle))
	copy(b[4:], u64le(size))
	return b
}

func dirEntryBytes(typ, attr uint8, size uint64, name string) []byte {
	b := make([]byte, usb2p.ReaddirEntryHdrLen+len(name))
	b[0] = typ
	b[1] = attr
	copy(b[4:], u64le(size))
	b[16] = byte(len(name))
	b[17] = byte(len(name) >> 8)
	copy(b[usb2p.ReaddirEntryHdrLen:], name)
	return b
}
