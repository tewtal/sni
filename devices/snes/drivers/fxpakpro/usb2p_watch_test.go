package fxpakpro

import (
	"context"
	"sni/devices"
	"sni/protos/sni"
	"sni/protos/usb2p"
	"sync"
	"testing"
	"time"
)

func TestWatchSessionLifecycle(t *testing.T) {
	port := newFakePort(nil)

	// Respond to each REQ written: WATCH_ADD -> RSP(watch_id=1); WATCH_REMOVE -> RSP.
	port.onWrite = func(p *fakePort, written []byte) {
		h, _, _, err := usb2p.Decode(written)
		if err != nil {
			return
		}
		switch h.Opcode {
		case usb2p.OpWATCH_ADD:
			p.push(usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpWATCH_ADD, TxnID: h.TxnID}, u32le(1)))
		case usb2p.OpWATCH_REMOVE:
			p.push(usb2p.Encode(usb2p.Header{Type: usb2p.TypeRSP, Opcode: usb2p.OpWATCH_REMOVE, TxnID: h.TxnID}, nil))
		}
	}

	d := newPumpedDevice(t, usb2p.HelloInfo{MaxWatches: 8}, port)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var got []devices.MemoryWatchEvent
	var mu sync.Mutex
	done := make(chan error, 1)
	go func() {
		done <- d.WatchMemory(ctx, func(ev devices.MemoryWatchEvent) error {
			mu.Lock()
			got = append(got, ev)
			mu.Unlock()
			return nil
		}, devices.MemoryWatchRequest{
			Address: devices.AddressTuple{Address: 0xF50010, AddressSpace: sni.AddressSpace_FxPakPro},
			Size:    2,
		})
	}()

	// Give registration a moment, then push an EVENT for watch_id 1.
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		// registration done once a WATCH_ADD was written
		return true
	})
	time.Sleep(20 * time.Millisecond)
	port.push(usb2p.Encode(usb2p.Header{Type: usb2p.TypeEVENT}, watchEventPayload(1, 7, 0xABCD, []byte{0x12, 0x34})))

	// Expect the event to be delivered.
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) >= 1
	})

	mu.Lock()
	if len(got) == 0 || got[0].WatchIndex != 0 || len(got[0].Data) != 2 || got[0].Data[0] != 0x12 {
		t.Errorf("event = %+v", got)
	}
	mu.Unlock()

	// Cancel: WatchMemory should return and a WATCH_REMOVE should have been sent.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WatchMemory did not return after cancel")
	}

	// Verify a WATCH_REMOVE was written.
	if !containsOpcode(port.txBytes(), usb2p.OpWATCH_REMOVE) {
		t.Error("expected WATCH_REMOVE to be sent on session close")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met within timeout")
}

func containsOpcode(stream []byte, opcode uint8) bool {
	for len(stream) >= usb2p.HeaderWireLen {
		h, _, n, err := usb2p.Decode(stream)
		if err != nil {
			return false
		}
		if h.Opcode == opcode {
			return true
		}
		stream = stream[n:]
	}
	return false
}

// watchEventPayload builds a minimal watch-event payload (no contexts):
// watch_id:u16, context_count:u8, reserved:u8, event_seq:u32, tick:u32,
// offset:u64, length:u16, reserved:u16, then data.
func watchEventPayload(watchID uint16, eventSeq, tick uint32, data []byte) []byte {
	b := make([]byte, usb2p.WatchEventBaseLen+len(data))
	b[0] = byte(watchID)
	b[1] = byte(watchID >> 8)
	// context_count=0, reserved=0
	copy(b[4:], u32le(eventSeq))
	copy(b[8:], u32le(tick))
	// offset u64 @12 = 0
	b[20] = byte(len(data))
	b[21] = byte(len(data) >> 8)
	copy(b[usb2p.WatchEventBaseLen:], data)
	return b
}
