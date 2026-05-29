package fxpakpro

import (
	"context"
	"sni/devices"
	"sni/protos/sni"
	"sni/protos/usb2p"
	"testing"
	"time"
)

// TestUSB2PLive exercises the USB2P path end-to-end against real hardware
// through the public Device interface (so it goes through the usb2pMode
// branches and the always-on pump). It is skipped when no device is present or
// the connected device did not negotiate USB2P.
func TestUSB2PLive(t *testing.T) {
	d := openExactDevice(t)
	defer d.Close()

	if !d.usb2pMode {
		t.Skip("connected device is not in USB2P mode (legacy fallback); skipping USB2P live test")
	}
	t.Logf("usb2p live caps: maxWatches=%d maxSegments=%d maxTxDat=%d",
		d.usb2pCaps.MaxWatches, d.usb2pCaps.MaxSegments, d.usb2pCaps.MaxTXDATPayload)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	addr := func(a uint32) devices.AddressTuple {
		return devices.AddressTuple{Address: a, AddressSpace: sni.AddressSpace_FxPakPro, MemoryMapping: sni.MemoryMapping_LoROM}
	}

	// 1) Single contiguous SRAM read.
	t.Run("single read", func(t *testing.T) {
		rsp, err := d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: addr(0xE00000), Size: 16})
		if err != nil {
			t.Fatal(err)
		}
		if len(rsp) != 1 || len(rsp[0].Data) != 16 {
			t.Fatalf("got %d responses, data len %d", len(rsp), len(rsp[0].Data))
		}
		t.Logf("read 16 bytes @ E00000: % x", rsp[0].Data)
	})

	// 2) Scatter read — two SNES-space ranges batched into one transaction.
	t.Run("scatter read", func(t *testing.T) {
		rsp, err := d.MultiReadMemory(ctx,
			devices.MemoryReadRequest{RequestAddress: addr(0xE00000), Size: 8},
			devices.MemoryReadRequest{RequestAddress: addr(0xE00100), Size: 8},
		)
		if err != nil {
			t.Fatal(err)
		}
		if len(rsp) != 2 || len(rsp[0].Data) != 8 || len(rsp[1].Data) != 8 {
			t.Fatalf("scatter response shape wrong: %+v", rsp)
		}
		t.Logf("scatter: %x | %x", rsp[0].Data, rsp[1].Data)
	})

	// 3) SRAM round-trip write then read-back.
	t.Run("write readback", func(t *testing.T) {
		const a = 0xE07FF0
		want := []byte{0x11, 0x22, 0x33, 0x44}
		if _, err := d.MultiWriteMemory(ctx, devices.MemoryWriteRequest{RequestAddress: addr(a), Data: want}); err != nil {
			t.Fatal(err)
		}
		rsp, err := d.MultiReadMemory(ctx, devices.MemoryReadRequest{RequestAddress: addr(a), Size: 4})
		if err != nil {
			t.Fatal(err)
		}
		for i, b := range want {
			if rsp[0].Data[i] != b {
				t.Errorf("readback[%d] = %#x, want %#x", i, rsp[0].Data[i], b)
			}
		}
	})

	// 4) Filesystem: list the root directory.
	t.Run("readdir", func(t *testing.T) {
		entries, err := d.ReadDirectory(ctx, "/")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("root has %d entries", len(entries))
		for i, e := range entries {
			if i >= 5 {
				t.Logf("  ... (%d more)", len(entries)-5)
				break
			}
			t.Logf("  %s (dir=%v)", e.Name, e.Type == sni.DirEntryType_Directory)
		}
	})

	// 5) INFO via FetchFields.
	t.Run("info", func(t *testing.T) {
		vals, err := d.FetchFields(ctx, sni.Field_DeviceName, sni.Field_DeviceVersion)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("device=%q version=%q", vals[0], vals[1])
		if vals[0] == "" {
			t.Error("empty device name")
		}
	})

	// 6) Memory watch: register a WRAM watch with INITIAL so the device emits one
	// baseline EVENT immediately, validating the pump's EVENT fan-out and the
	// WATCH_ADD/REMOVE lifecycle on real hardware.
	t.Run("watch", func(t *testing.T) {
		wctx, wcancel := context.WithTimeout(ctx, 3*time.Second)
		defer wcancel()

		events := make(chan devices.MemoryWatchEvent, 4)
		errc := make(chan error, 1)
		go func() {
			errc <- d.WatchMemory(wctx, func(ev devices.MemoryWatchEvent) error {
				select {
				case events <- ev:
				default:
				}
				return nil
			}, devices.MemoryWatchRequest{
				Address:    addr(0xF50010),
				Size:       4,
				IntervalMs: 4,
				Initial:    true,
			})
		}()

		select {
		case ev := <-events:
			t.Logf("watch event: idx=%d tick=%d seq=%d data=% x", ev.WatchIndex, ev.Tick, ev.Sequence, ev.Data)
			if len(ev.Data) != 4 {
				t.Errorf("watch event data len = %d, want 4", len(ev.Data))
			}
		case <-time.After(2 * time.Second):
			t.Error("no INITIAL watch event within 2s")
		}

		wcancel()
		if err := <-errc; err != nil && err != context.Canceled && err != context.DeadlineExceeded {
			// WatchMemory returns the context error on cancel; anything else is a fault.
			t.Logf("WatchMemory returned: %v", err)
		}
	})

	// 7) Raw frame passthrough: send a real USB2P INFO REQ through the raw bidi
	// path with a client-chosen txn id; expect the device's INFO RSP back with
	// the client txn id restored (validates txn remap + the raw session).
	t.Run("raw frame", func(t *testing.T) {
		rctx, rcancel := context.WithTimeout(ctx, 3*time.Second)
		defer rcancel()

		const clientTxn = 0x4242
		incoming := make(chan []byte, 1)
		sink := &liveRawSink{frames: make(chan []byte, 8)}

		go func() { _ = d.RawFrame(rctx, nil, incoming, sink) }()

		incoming <- usb2p.InfoRequest(clientTxn)

		select {
		case fr := <-sink.frames:
			h, _, _, err := usb2p.Decode(fr)
			if err != nil {
				t.Fatalf("decode raw response: %v", err)
			}
			t.Logf("raw response: type=%d opcode=%#x txn=%#x", h.Type, h.Opcode, h.TxnID)
			if h.TxnID != clientTxn {
				t.Errorf("raw response txn = %#x, want client txn %#x (remap not reversed)", h.TxnID, clientTxn)
			}
			if h.Opcode != usb2p.OpINFO {
				t.Errorf("raw response opcode = %#x, want INFO", h.Opcode)
			}
		case <-time.After(2 * time.Second):
			t.Error("no raw frame response within 2s")
		}
	})
}

type liveRawSink struct {
	frames chan []byte
}

func (s *liveRawSink) Frame(frame []byte) error {
	select {
	case s.frames <- append([]byte(nil), frame...):
	default:
	}
	return nil
}
func (s *liveRawSink) Error(message string) error { return nil }
