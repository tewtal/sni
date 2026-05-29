package fxpakpro

import (
	"context"
	"fmt"
	"sni/devices"
	"sni/protos/usb2p"
	"sync"
	"time"

	"go.bug.st/serial"
)

type Device struct {
	lock sync.Mutex
	f    serial.Port

	isClosed bool

	// usb2p holds the negotiated USB2P state once the CDC stream has been
	// upgraded. usb2pMode reports whether USB2P is active on this connection;
	// when false the device speaks the legacy USBA protocol.
	usb2pMode bool
	usb2pCaps usb2p.HelloInfo
	usb2pTxn  uint32

	// The frame pump is the single reader of the CDC stream while USB2P is active
	// (started in startPump, stopped in Close).
	usb2pPump       *usb2pPump
	usb2pPumpCancel context.CancelFunc
	// usb2pTxnGate allows one in-flight transaction at a time across all clients
	// (the device is max_outstanding=1). 1-slot channel created in startPump;
	// nil before USB2P is active.
	usb2pTxnGate chan struct{}

	// usb2pSeq serializes multi-transaction sequences that must be atomic against
	// other clients (e.g. the WRAM USB EXE trampoline), distinct from the
	// per-write wire lock d.lock.
	usb2pSeq sync.Mutex
}

func (d *Device) FatalError(cause error) devices.DeviceError {
	return devices.DeviceFatal(fmt.Sprintf("fxpakpro: %v", cause), cause)
}

func (d *Device) NonFatalError(cause error) devices.DeviceError {
	return devices.DeviceNonFatal(fmt.Sprintf("fxpakpro: %v", cause), cause)
}

// Init runs the legacy USBA initialization: an INFO request to confirm the
// device is in a valid, responsive state (a self-healing close/open loop on
// failure). USB2P negotiation is handled separately by initUSB2P; the driver's
// openDevice tries USB2P first and falls back to this.
func (d *Device) Init() (err error) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Second*2))
	defer cancel()

	// run an INFO request to make sure the fxpakpro is in a valid state, else this should
	// hopefully be a self-healing close/open loop:
	var version, device, rom string
	version, device, rom, err = d.info(ctx)
	if err != nil {
		return
	}
	if len(version) == 0 {
		err = d.FatalError(fmt.Errorf("bad INFO response; device version is empty"))
		return
	}
	if len(device) == 0 {
		err = d.FatalError(fmt.Errorf("bad INFO response; device name is empty"))
		return
	}
	if len(rom) == 0 {
		err = d.FatalError(fmt.Errorf("bad INFO response; rom name is empty"))
		return
	}

	return
}

func (d *Device) IsClosed() bool {
	return d.isClosed
}

func (d *Device) Close() (err error) {
	// Stop the pump first so its reader goroutine exits before the port closes.
	d.stopPump()
	err = d.f.Close()
	d.isClosed = true
	return
}

type lockedKeyType int

var lockedKey lockedKeyType

func shouldLock(ctx context.Context) bool {
	return ctx.Value(lockedKey) == nil
}

// acquireUSB2PTxn takes the single transaction token, blocking until it is free
// or ctx is cancelled. The gate is created in startPump, so this is only ever
// called once USB2P is active.
func (d *Device) acquireUSB2PTxn(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-d.usb2pTxnGate:
		return nil
	}
}

func (d *Device) releaseUSB2PTxn() {
	select {
	case d.usb2pTxnGate <- struct{}{}:
	default:
		panic("fxpakpro: usb2p transaction gate released while already idle")
	}
}

type fxpakproError uint8

func (f fxpakproError) Error() string {
	return fmt.Sprintf("fxpakpro responded with error code %d", f)
}
