package fxpakpro

import (
	"context"
	"fmt"
	"sni/devices"
	"sni/protos/usb2p"
	"sync"

	"google.golang.org/grpc/codes"
)

// usb2pRawSession is one client's raw-frame channel. Client frames have their
// transaction ids rewritten into a private session namespace (so clients cannot
// collide), are written, and the device's responses are routed back with the ids
// reversed. EVENT frames (txn 0) go to every raw client. The gate (see gate())
// rejects frames that would disrupt others while the device is shared.
type usb2pRawSession struct {
	d    *Device
	pump *usb2pPump

	// outbound frames decoded from the device, delivered to the client with
	// client-namespace txn ids restored.
	out chan usb2pFrame

	unsub  func()
	closed bool

	mu              sync.Mutex
	sessionToClient map[uint32]uint32 // session txn -> client txn (for reversing)
	clientToSession map[uint32]uint32 // client txn -> session txn (stable for txn lifetime)
	ownerCh         chan usb2pFrame   // pump delivers owned-txn frames here
}

// startRawSession subscribes to the pump and returns a raw session driven via
// submit() and outbound(); close() releases the subscription.
func (d *Device) startRawSession() (*usb2pRawSession, error) {
	pump := d.pump()
	if pump == nil {
		return nil, fmt.Errorf("usb2p raw: pump not running")
	}

	s := &usb2pRawSession{
		d:               d,
		pump:            pump,
		out:             make(chan usb2pFrame, 128),
		ownerCh:         make(chan usb2pFrame, 128),
		sessionToClient: make(map[uint32]uint32),
		clientToSession: make(map[uint32]uint32),
	}

	// Raw clients receive all EVENT frames, unfiltered.
	eventCh, unsub := pump.subscribe(func(h usb2p.Header, _ []byte) bool {
		return h.Type == usb2p.TypeEVENT
	})
	s.unsub = unsub

	go s.route(eventCh)
	return s, nil
}

// route merges owned-transaction responses (with txn ids reversed to the
// client's namespace) and EVENT frames onto the out channel, until both inputs
// close.
func (s *usb2pRawSession) route(eventCh <-chan usb2pFrame) {
	defer close(s.out)
	for eventCh != nil || s.ownerCh != nil {
		select {
		case f, ok := <-s.ownerCh:
			if !ok {
				s.ownerCh = nil
				continue
			}
			s.mu.Lock()
			clientTxn, known := s.sessionToClient[f.h.TxnID]
			releaseTxn := false
			if isUSB2PTxnComplete(f.h) {
				if known {
					delete(s.clientToSession, clientTxn)
					delete(s.sessionToClient, f.h.TxnID)
					s.pump.release(f.h.TxnID)
					releaseTxn = true
				}
			}
			s.mu.Unlock()
			if releaseTxn {
				s.d.releaseUSB2PTxn()
			}
			if known {
				f.h.TxnID = clientTxn
			}
			s.deliver(f)
		case f, ok := <-eventCh:
			if !ok {
				eventCh = nil
				continue
			}
			s.deliver(f)
		}
	}
}

func (s *usb2pRawSession) deliver(f usb2pFrame) {
	select {
	case s.out <- f:
	default: // client slow; drop (raw client must tolerate loss + resync out-of-band)
	}
}

// submit validates and sends one client frame. It returns a non-nil error to
// report back to the client without tearing the stream down.
func (s *usb2pRawSession) submit(ctx context.Context, frame []byte) error {
	h, _, _, err := usb2p.Decode(frame)
	if err != nil {
		return fmt.Errorf("bad frame: %w", err)
	}

	if err := s.gate(h); err != nil {
		return err
	}

	// REQ and its following DAT frames must share one session txn for the whole
	// transaction lifetime.
	sessionTxn, created, err := s.claimOrReuseTxn(ctx, h)
	if err != nil {
		return err
	}

	rewritten := usb2p.WithTxnID(frame, sessionTxn)
	if err := s.d.writeFrame(ctx, rewritten); err != nil {
		if created {
			s.forgetTxn(sessionTxn)
		}
		return fmt.Errorf("send: %w", err)
	}
	return nil
}

// claimOrReuseTxn returns the session txn to use for an inbound client frame.
// A REQ starts a new mapping; continuation DAT frames reuse the existing one.
func (s *usb2pRawSession) claimOrReuseTxn(ctx context.Context, h usb2p.Header) (uint32, bool, error) {
	s.mu.Lock()
	if sessionTxn, ok := s.clientToSession[h.TxnID]; ok {
		s.mu.Unlock()
		if h.Type == usb2p.TypeREQ {
			return 0, false, fmt.Errorf("client txn %d already active", h.TxnID)
		}
		return sessionTxn, false, nil
	}
	activeTxns := len(s.clientToSession)
	s.mu.Unlock()

	if h.Type == usb2p.TypeDAT {
		return 0, false, fmt.Errorf("DAT for unknown client txn %d", h.TxnID)
	}
	if activeTxns > 0 {
		return 0, false, fmt.Errorf("another raw transaction is already active on this stream")
	}
	if err := s.d.acquireUSB2PTxn(ctx); err != nil {
		return 0, false, fmt.Errorf("waiting for device transaction slot: %w", err)
	}

	sessionTxn := s.d.usb2pNextTxnID()
	if err := s.pump.claim(sessionTxn, s.ownerCh); err != nil {
		s.d.releaseUSB2PTxn()
		return 0, false, err
	}

	s.mu.Lock()
	s.sessionToClient[sessionTxn] = h.TxnID
	s.clientToSession[h.TxnID] = sessionTxn
	s.mu.Unlock()

	return sessionTxn, true, nil
}

func (s *usb2pRawSession) forgetTxn(sessionTxn uint32) {
	s.mu.Lock()
	if clientTxn, ok := s.sessionToClient[sessionTxn]; ok {
		delete(s.clientToSession, clientTxn)
	}
	delete(s.sessionToClient, sessionTxn)
	s.mu.Unlock()
	s.pump.release(sessionTxn)
	s.d.releaseUSB2PTxn()
}

// gate rejects frames that would disrupt other clients while the device is
// shared: stream-global RESYNC, device-global WATCH_CLEAR, and CANCEL (whose
// target txn cannot be mapped to a client safely). An exclusive client may use
// them freely.
func (s *usb2pRawSession) gate(h usb2p.Header) error {
	if !s.deviceShared() {
		return nil
	}
	switch {
	case h.Type == usb2p.TypeRESYNC || h.Opcode == usb2p.OpRESYNC:
		return fmt.Errorf("RESYNC not allowed while device is shared by other clients")
	case h.Opcode == usb2p.OpWATCH_CLEAR:
		return fmt.Errorf("WATCH_CLEAR not allowed while device is shared (would remove other clients' watches)")
	case h.Type == usb2p.TypeCANCEL || h.Opcode == usb2p.OpCANCEL:
		return fmt.Errorf("CANCEL not allowed while device is shared by other clients")
	}
	return nil
}

// deviceShared reports whether other consumers (watch sessions or other raw
// clients) are subscribed to the pump alongside this session.
func (s *usb2pRawSession) deviceShared() bool {
	return s.pump.subscriberCount() > 1
}

// out exposes the merged response+event stream to the client.
func (s *usb2pRawSession) outbound() <-chan usb2pFrame { return s.out }

func (s *usb2pRawSession) close() {
	if s.closed {
		return
	}
	s.closed = true
	if s.unsub != nil {
		s.unsub()
	}
	// Release any still-claimed txns.
	s.mu.Lock()
	for sessionTxn, clientTxn := range s.sessionToClient {
		delete(s.clientToSession, clientTxn)
		delete(s.sessionToClient, sessionTxn)
		s.pump.release(sessionTxn)
		s.d.releaseUSB2PTxn()
	}
	s.mu.Unlock()
	close(s.ownerCh)
}

// isUSB2PTxnComplete reports whether a frame terminates its transaction under
// USB2P semantics: a NAK, a DAT carrying LAST, or an RSP for a non-streaming op.
// READ/FREAD stream DAT until LAST; READDIR returns a single DAT batch after the
// leading RSP, and some firmware omits LAST on that batch, so the first READDIR
// DAT is terminal.
func isUSB2PTxnComplete(h usb2p.Header) bool {
	switch h.Type {
	case usb2p.TypeNAK:
		return true
	case usb2p.TypeDAT:
		if h.Opcode == usb2p.OpREADDIR {
			return true
		}
		return h.Flags&usb2p.FlagLAST != 0
	case usb2p.TypeRSP:
		switch h.Opcode {
		case usb2p.OpREAD, usb2p.OpFREAD, usb2p.OpREADDIR:
			return false // streaming: completes on the following LAST DAT
		default:
			return true
		}
	default:
		return false
	}
}

// RawFrame implements devices.DeviceRawFrame: it blocks for the channel's
// lifetime, forwarding frames from incoming to the device and device frames to
// sink. onOpen reports the negotiated limits once up front. Returns when ctx is
// cancelled, incoming closes, or a sink/transport error occurs.
func (d *Device) RawFrame(
	ctx context.Context,
	onOpen func(protocol string, limits map[string]uint32) error,
	incoming <-chan []byte,
	sink devices.RawFrameSink,
) error {
	if !d.usb2pMode {
		return rawFrameUnsupported()
	}

	sess, err := d.startRawSession()
	if err != nil {
		return err
	}
	defer sess.close()

	if onOpen != nil {
		limits := map[string]uint32{
			"maxTxDatPayload": uint32(d.usb2pCaps.MaxTXDATPayload),
			"maxRxPayload":    uint32(d.usb2pCaps.MaxRXMessagePayload),
			"maxSegments":     uint32(d.usb2pCaps.MaxSegments),
			"maxWatches":      uint32(d.usb2pCaps.MaxWatches),
		}
		if err := onOpen("usb2p", limits); err != nil {
			return err
		}
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case frame, ok := <-incoming:
			if !ok {
				return nil // client closed its send side
			}
			if err := sess.submit(ctx, frame); err != nil {
				// Non-fatal: report a frame-level error and keep the stream open.
				if derr := sink.Error(err.Error()); derr != nil {
					return derr
				}
			}
		case f, ok := <-sess.outbound():
			if !ok {
				return fmt.Errorf("raw frame: device stream closed")
			}
			if err := sink.Frame(usb2p.Encode(f.h, f.payload)); err != nil {
				return err
			}
		}
	}
}

// rawFrameUnsupported is returned when raw frames are requested on a device not
// in USB2P mode.
func rawFrameUnsupported() error {
	return devices.WithCode(codes.Unimplemented, fmt.Errorf("raw frames require a USB2P device"))
}
