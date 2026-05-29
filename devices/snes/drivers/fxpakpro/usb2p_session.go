package fxpakpro

import (
	"context"
	"fmt"
	"sni/protos/usb2p"
	"sync/atomic"
)

// errUSB2PIdle signals a quiet wire: the read timed out before any frame bytes
// arrived. The pump keeps waiting on it rather than failing. A timeout after
// partial frame bytes is a desync and surfaces as a normal error.
var errUSB2PIdle = fmt.Errorf("usb2p: idle")

// readUSB2PFrame reads one complete USB2P frame (header+CRC prefix, then the
// declared payload) and validates it via usb2p.Decode. It is the only reader of
// the wire; the always-on pump calls it in a loop.
func (d *Device) readUSB2PFrame(ctx context.Context, maxPayload int) (usb2p.Header, []byte, error) {
	// One allocation per frame, contiguous for Decode: read the header first,
	// then size the frame and read the payload directly after it.
	var hdr [usb2p.HeaderWireLen]byte
	if n, err := readExact(ctx, d.f, uint32(usb2p.HeaderWireLen), hdr[:]); err != nil {
		if n == 0 && ctx.Err() == nil {
			return usb2p.Header{}, nil, errUSB2PIdle
		}
		return usb2p.Header{}, nil, fmt.Errorf("usb2p read header: %w", err)
	}
	payloadLen, err := usb2p.PayloadLen(hdr[:])
	if err != nil {
		return usb2p.Header{}, nil, err
	}
	if payloadLen > maxPayload {
		return usb2p.Header{}, nil, fmt.Errorf("usb2p frame payload too large: %d > %d", payloadLen, maxPayload)
	}

	frame := make([]byte, usb2p.HeaderWireLen+payloadLen)
	copy(frame, hdr[:])
	if payloadLen > 0 {
		if _, err := readExact(ctx, d.f, uint32(payloadLen), frame[usb2p.HeaderWireLen:]); err != nil {
			return usb2p.Header{}, nil, fmt.Errorf("usb2p read payload: %w", err)
		}
	}

	h, payload, _, err := usb2p.Decode(frame)
	if err != nil {
		return usb2p.Header{}, nil, err
	}
	return h, payload, nil
}

// usb2pFrameVisitor receives a transaction's response frames in order, returning
// done=true on the terminal frame or an error to abort. payload is valid only
// for the call.
type usb2pFrameVisitor func(h usb2p.Header, payload []byte) (done bool, err error)

// usb2pTransact runs one transaction: it takes the transaction gate, claims
// txnID on the pump, writes reqFrames, feeds each response frame to visit until
// done, then releases. The gate enforces the device's max_outstanding=1.
func (d *Device) usb2pTransact(ctx context.Context, reqFrames []byte, txnID uint32, visit usb2pFrameVisitor) error {
	pump := d.pump()
	if pump == nil {
		return fmt.Errorf("usb2p: pump not running")
	}
	if err := d.acquireUSB2PTxn(ctx); err != nil {
		return fmt.Errorf("usb2p request: %w", err)
	}
	defer d.releaseUSB2PTxn()

	ch := make(chan usb2pFrame, usb2p.MaxSegments+2)
	if err := pump.claim(txnID, ch); err != nil {
		return err
	}
	defer pump.release(txnID)

	d.lock.Lock()
	werr := sendSerial(ctx, d.f, reqFrames)
	d.lock.Unlock()
	if werr != nil {
		return fmt.Errorf("usb2p send request: %w", werr)
	}

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("usb2p request: %w", ctx.Err())
		case f, ok := <-ch:
			if !ok {
				return fmt.Errorf("usb2p request: pump closed")
			}
			if f.h.Type == usb2p.TypeNAK {
				return fmt.Errorf("usb2p device NAK: status %s", usb2p.StatusString(f.h.Status))
			}
			done, verr := visit(f.h, f.payload)
			if verr != nil {
				return verr
			}
			if done {
				return nil
			}
		}
	}
}

// usb2pRequest sends one request frame and collects response payloads in order
// until isComplete reports done. Used by the header-only ops (HELLO, INFO,
// control, watch add/remove).
func (d *Device) usb2pRequest(ctx context.Context, reqFrame []byte, isComplete func(usb2p.Header) bool) (usb2p.Header, [][]byte, error) {
	txnID, err := usb2p.FrameTxnID(reqFrame)
	if err != nil {
		return usb2p.Header{}, nil, err
	}
	var last usb2p.Header
	var payloads [][]byte
	err = d.usb2pTransact(ctx, reqFrame, txnID, func(h usb2p.Header, payload []byte) (bool, error) {
		payloads = append(payloads, append([]byte(nil), payload...))
		last = h
		return isComplete(h), nil
	})
	if err != nil {
		return usb2p.Header{}, nil, err
	}
	return last, payloads, nil
}

// usb2pInfo runs an INFO transaction over USB2P and returns the decoded fields.
func (d *Device) usb2pInfo(ctx context.Context) (usb2p.Info, error) {
	req := usb2p.InfoRequest(d.usb2pNextTxnID())
	h, payloads, err := d.usb2pRequest(ctx, req, func(h usb2p.Header) bool {
		return h.Type == usb2p.TypeRSP
	})
	if err != nil {
		return usb2p.Info{}, err
	}
	if h.Status != usb2p.StatusOK {
		return usb2p.Info{}, fmt.Errorf("usb2p info: device status %s", usb2p.StatusString(h.Status))
	}
	if len(payloads) == 0 {
		return usb2p.Info{}, fmt.Errorf("usb2p info: empty response")
	}
	return usb2p.ParseInfo(payloads[0])
}

// usb2pHello runs the HELLO handshake and returns the negotiated capabilities.
func (d *Device) usb2pHello(ctx context.Context) (usb2p.HelloInfo, error) {
	req := usb2p.HeaderOnly(usb2p.TypeREQ, usb2p.OpHELLO, d.usb2pNextTxnID(), 0)
	h, payloads, err := d.usb2pRequest(ctx, req, func(h usb2p.Header) bool {
		return h.Type == usb2p.TypeRSP
	})
	if err != nil {
		return usb2p.HelloInfo{}, err
	}
	if h.Status != usb2p.StatusOK {
		return usb2p.HelloInfo{}, fmt.Errorf("usb2p hello: device status %s", usb2p.StatusString(h.Status))
	}
	if len(payloads) == 0 {
		return usb2p.HelloInfo{}, fmt.Errorf("usb2p hello: empty response")
	}
	return usb2p.ParseHello(payloads[0])
}

// usb2pNextTxnID allocates a monotonically increasing nonzero transaction id,
// atomically (callers run concurrently). Zero is reserved for EVENT frames.
func (d *Device) usb2pNextTxnID() uint32 {
	for {
		id := atomic.AddUint32(&d.usb2pTxn, 1)
		if id != 0 {
			return id
		}
	}
}
