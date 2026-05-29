package fxpakpro

import (
	"context"
	"fmt"
	"sni/protos/usb2p"
	"sync"
)

// usb2pPump is the single reader of the CDC stream while USB2P is active. It
// routes response frames (RSP/DAT/NAK) to the txn owner that claimed their
// txn_id and fans EVENT frames (txn_id == 0) out to subscribers. Owners are
// registered via claim (see usb2pTransact and usb2pRawSession).
type usb2pPump struct {
	read func(ctx context.Context, maxPayload int) (usb2p.Header, []byte, error)

	mu      sync.Mutex
	owners  map[uint32]chan usb2pFrame // txn owners, by txn_id
	subs    map[int]*usb2pSubscriber
	nextSub int

	err error // terminal error that stopped the pump
}

type usb2pFrame struct {
	h       usb2p.Header
	payload []byte
}

// usb2pSubscriber receives EVENT frames matching its filter.
type usb2pSubscriber struct {
	filter func(usb2p.Header, []byte) bool
	ch     chan usb2pFrame
}

// startPump starts the device's frame pump if not already running. Called once
// from initUSB2P. The caller must hold d.lock (Init holds the device).
func (d *Device) startPump() {
	if d.usb2pPump != nil {
		return
	}
	// One-slot transaction gate, primed with the single available token (the
	// device is max_outstanding=1; see acquireUSB2PTxn).
	d.usb2pTxnGate = make(chan struct{}, 1)
	d.usb2pTxnGate <- struct{}{}

	pump := newUSB2PPump(d.readUSB2PFrame)
	ctx, cancel := context.WithCancel(context.Background())
	d.usb2pPump = pump
	d.usb2pPumpCancel = cancel
	go pump.run(ctx)
}

// stopPump stops the pump and unblocks its readers. Called from Close.
func (d *Device) stopPump() {
	if d.usb2pPumpCancel != nil {
		d.usb2pPumpCancel()
		d.usb2pPumpCancel = nil
	}
	d.usb2pPump = nil
}

// pump returns the running pump (nil only before initUSB2P / after Close).
func (d *Device) pump() *usb2pPump { return d.usb2pPump }

// writeFrame writes a raw frame to the device under the device lock (the device
// is max_outstanding=1, so the wire write must be serialized).
func (d *Device) writeFrame(ctx context.Context, frame []byte) error {
	d.lock.Lock()
	defer d.lock.Unlock()
	return sendSerial(ctx, d.f, frame)
}

func newUSB2PPump(read func(ctx context.Context, maxPayload int) (usb2p.Header, []byte, error)) *usb2pPump {
	return &usb2pPump{
		read:   read,
		owners: make(map[uint32]chan usb2pFrame),
		subs:   make(map[int]*usb2pSubscriber),
	}
}

// run is the pump loop. It reads frames until the context is cancelled or a
// read error occurs, routing each frame. On exit it records the terminal error
// and closes all owner channels (via fail) so waiters unblock.
func (p *usb2pPump) run(ctx context.Context) {
	for {
		if err := ctx.Err(); err != nil {
			p.fail(err)
			return
		}
		h, payload, err := p.read(ctx, usb2p.MaxRXPayload)
		if err == errUSB2PIdle {
			continue // quiet wire; keep waiting for a frame
		}
		if err != nil {
			p.fail(err)
			return
		}
		// copy payload out: the reader's buffer is reused on the next read.
		cp := append([]byte(nil), payload...)
		p.route(h, cp)
	}
}

func (p *usb2pPump) route(h usb2p.Header, payload []byte) {
	if h.Type == usb2p.TypeEVENT {
		p.mu.Lock()
		for _, s := range p.subs {
			if s.filter == nil || s.filter(h, payload) {
				select {
				case s.ch <- usb2pFrame{h, payload}:
				default: // subscriber slow; drop (device also coalesces/reports drops)
				}
			}
		}
		p.mu.Unlock()
		return
	}

	p.mu.Lock()
	owner, ok := p.owners[h.TxnID]
	p.mu.Unlock()
	if !ok {
		return // stray response for an unknown/released txn; ignore
	}
	select {
	case owner <- usb2pFrame{h, payload}:
	default: // owner slow; drop (caller must tolerate loss/resync)
	}
}

func (p *usb2pPump) fail(err error) {
	p.mu.Lock()
	p.err = err
	for id, ch := range p.owners {
		close(ch)
		delete(p.owners, id)
	}
	p.mu.Unlock()
}

// claim registers an owner for txnID: every frame the pump reads for that txn is
// delivered to ch until release(txnID) is called or the pump fails (which closes
// the channel). One channel may own multiple txn ids (a raw session owns all of
// its in-flight txns through a single channel).
func (p *usb2pPump) claim(txnID uint32, ch chan usb2pFrame) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	if _, exists := p.owners[txnID]; exists {
		return fmt.Errorf("usb2p pump: txn %d already owned", txnID)
	}
	p.owners[txnID] = ch
	return nil
}

// release removes a txn owner registration. The channel is not closed here; the
// owning caller owns the channel's lifetime.
func (p *usb2pPump) release(txnID uint32) {
	p.mu.Lock()
	delete(p.owners, txnID)
	p.mu.Unlock()
}

// subscriberCount returns the number of active EVENT subscribers.
func (p *usb2pPump) subscriberCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.subs)
}

// subscribe registers an EVENT subscriber with an optional filter and returns
// its channel plus an unsubscribe func.
func (p *usb2pPump) subscribe(filter func(usb2p.Header, []byte) bool) (<-chan usb2pFrame, func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id := p.nextSub
	p.nextSub++
	sub := &usb2pSubscriber{filter: filter, ch: make(chan usb2pFrame, 64)}
	p.subs[id] = sub
	return sub.ch, func() {
		p.mu.Lock()
		if s, ok := p.subs[id]; ok {
			delete(p.subs, id)
			close(s.ch)
		}
		p.mu.Unlock()
	}
}
