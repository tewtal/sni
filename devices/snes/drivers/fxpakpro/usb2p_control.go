package fxpakpro

import (
	"context"
	"fmt"
	"sni/protos/usb2p"
)

// usb2pControl issues a header-only control command (build is its request
// encoder, name labels errors) and awaits its RSP. A NAK or non-OK status is
// non-fatal; transport/framing failures are fatal.
func (d *Device) usb2pControl(ctx context.Context, name string, build func(txnID uint32) []byte) error {
	req := build(d.usb2pNextTxnID())
	h, _, err := d.usb2pRequest(ctx, req, func(h usb2p.Header) bool {
		return h.Type == usb2p.TypeRSP
	})
	if err != nil {
		return d.FatalError(fmt.Errorf("%s: %w", name, err))
	}
	if h.Status != usb2p.StatusOK {
		return d.NonFatalError(fmt.Errorf("%s: device status %s", name, usb2p.StatusString(h.Status)))
	}
	return nil
}
