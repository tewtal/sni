package fxpakpro

import (
	"context"
	"io"
	"sni/protos/usb2p"
	"testing"
	"time"
)

// frameReader replays a fixed sequence of decoded frames, then blocks until ctx
// is cancelled (simulating a quiet wire).
type frameReader struct {
	frames []usb2pFrame
	idx    int
}

func (r *frameReader) read(ctx context.Context, _ int) (usb2p.Header, []byte, error) {
	if r.idx < len(r.frames) {
		f := r.frames[r.idx]
		r.idx++
		return f.h, f.payload, nil
	}
	<-ctx.Done()
	return usb2p.Header{}, nil, ctx.Err()
}

func ev(data []byte) usb2pFrame {
	return usb2pFrame{h: usb2p.Header{Type: usb2p.TypeEVENT}, payload: data}
}

// recv reads one frame from ch within a short deadline, failing the test on a
// timeout or a closed channel.
func recv(t *testing.T, ch <-chan usb2pFrame) usb2pFrame {
	t.Helper()
	select {
	case f, ok := <-ch:
		if !ok {
			t.Fatal("channel closed before a frame arrived")
		}
		return f
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for a frame")
		return usb2pFrame{}
	}
}

func TestPumpTxnDemux(t *testing.T) {
	// Two interleaved transactions: txn 5 (RSP) and txn 6 (RSP+DAT LAST), plus an
	// EVENT in between that must reach the subscriber and not derail either txn.
	r := &frameReader{frames: []usb2pFrame{
		{h: usb2p.Header{Type: usb2p.TypeRSP, TxnID: 6}, payload: u64le(4)},
		{h: usb2p.Header{Type: usb2p.TypeEVENT}, payload: []byte{0xEE}},
		{h: usb2p.Header{Type: usb2p.TypeRSP, TxnID: 5, Status: usb2p.StatusOK}, payload: []byte{1, 2}},
		{h: usb2p.Header{Type: usb2p.TypeDAT, TxnID: 6, Flags: usb2p.FlagLAST}, payload: []byte{9, 9, 9, 9}},
	}}
	p := newUSB2PPump(r.read)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	// Claim both txns and subscribe to events before running, so the pump can
	// route every frame to its owner.
	ch5 := make(chan usb2pFrame, 4)
	ch6 := make(chan usb2pFrame, 4)
	if err := p.claim(5, ch5); err != nil {
		t.Fatal(err)
	}
	if err := p.claim(6, ch6); err != nil {
		t.Fatal(err)
	}
	evCh, _ := p.subscribe(nil)

	go p.run(ctx)

	if f := recv(t, ch6); f.h.Type != usb2p.TypeRSP || f.h.TxnID != 6 {
		t.Errorf("txn6 first = %+v", f.h)
	}
	if f := recv(t, evCh); f.h.Type != usb2p.TypeEVENT {
		t.Errorf("event = %+v", f.h)
	}
	if f := recv(t, ch5); f.h.Type != usb2p.TypeRSP || f.h.TxnID != 5 {
		t.Errorf("txn5 = %+v", f.h)
	}
	if f := recv(t, ch6); f.h.Type != usb2p.TypeDAT || f.h.Flags&usb2p.FlagLAST == 0 {
		t.Errorf("txn6 DAT = %+v", f.h)
	}
}

func TestPumpEventFanout(t *testing.T) {
	r := &frameReader{frames: []usb2pFrame{
		ev([]byte{0x01}),
		ev([]byte{0x02}),
	}}
	p := newUSB2PPump(r.read)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	// One subscriber takes all events; another only those whose first byte is 2.
	allCh, _ := p.subscribe(nil)
	twoCh, _ := p.subscribe(func(_ usb2p.Header, payload []byte) bool {
		return len(payload) > 0 && payload[0] == 0x02
	})

	go p.run(ctx)

	got := 0
	timeout := time.After(time.Second)
	for got < 2 {
		select {
		case <-allCh:
			got++
		case <-timeout:
			t.Fatalf("only got %d of 2 events on allCh", got)
		}
	}

	if f := recv(t, twoCh); f.payload[0] != 0x02 {
		t.Errorf("filtered sub got %v", f.payload)
	}
}

func TestPumpTerminalError(t *testing.T) {
	// Reader that errors immediately; a claimed txn's channel must be closed so
	// its owner unblocks.
	r := func(ctx context.Context, _ int) (usb2p.Header, []byte, error) {
		return usb2p.Header{}, nil, io.ErrClosedPipe
	}
	p := newUSB2PPump(r)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	ch := make(chan usb2pFrame, 1)
	if err := p.claim(1, ch); err != nil {
		t.Fatal(err)
	}
	go p.run(ctx)

	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected owner channel to be closed on terminal error")
		}
	case <-time.After(time.Second):
		t.Fatal("owner channel was not closed after pump terminated")
	}

	// After a terminal error, further claims are rejected with that error.
	if err := p.claim(2, make(chan usb2pFrame, 1)); err == nil {
		t.Fatal("expected claim to fail after terminal error")
	}
}
