package fxpakpro

import (
	"context"
	"fmt"
	"log"
	"sni/protos/usb2p"
	"time"
)

// resetSession toggles DTR off→on with an input-buffer flush in between, giving
// a clean CDC session boundary before the upgrade even if a prior process left
// the device mid-frame or in USB2P mode. Errors are best-effort.
func (d *Device) resetSession() {
	_ = d.f.SetDTR(false)
	time.Sleep(50 * time.Millisecond)
	_ = d.f.ResetInputBuffer()
	_ = d.f.SetDTR(true)
}

// upgradeToUSB2P performs the legacy->USB2P upgrade: it sends a 512-byte USBA
// command with opcode OpCDC2P and expects a 512-byte USBA response (OpRESPONSE,
// error byte 0). On success the CDC stream thereafter carries USB2P frames.
// Legacy-only firmware NAKs or ignores the opcode; the caller treats any error
// as "USB2P unavailable" and falls back to legacy. Caller must hold d.lock.
func (d *Device) upgradeToUSB2P(ctx context.Context) error {
	d.resetSession()

	sb := make([]byte, 512)
	sb[0], sb[1], sb[2], sb[3] = byte('U'), byte('S'), byte('B'), byte('A')
	sb[4] = byte(OpCDC2P)
	sb[6] = byte(FlagNONE)

	if err := sendSerialChunked(d.f, 512, sb); err != nil {
		return fmt.Errorf("usb2p upgrade: send: %w", err)
	}

	if err := recvSerial(ctx, d.f, sb, 512); err != nil {
		return fmt.Errorf("usb2p upgrade: recv: %w", err)
	}
	if sb[0] != 'U' || sb[1] != 'S' || sb[2] != 'B' || sb[3] != 'A' {
		return fmt.Errorf("usb2p upgrade: response missing USBA header: %x", sb[0:4])
	}
	if sb[4] != byte(OpRESPONSE) {
		return fmt.Errorf("usb2p upgrade: wrong response opcode: $%02x", sb[4])
	}
	if ec := sb[5]; ec != 0 {
		return fmt.Errorf("usb2p upgrade: device rejected upgrade: %w", fxpakproError(ec))
	}
	return nil
}

// initUSB2P brings the connection up in USB2P mode: upgrade the stream, start
// the pump, then negotiate HELLO and confirm with INFO. Returns whether USB2P
// became active; false means fall back to legacy. The upgrade ACK alone is not
// sufficient — some firmware ACKs OP_CDC2P then never answers HELLO. Because the
// upgrade mutates the stream one-way, the caller must reopen the port before
// using legacy after a false return. Caller must hold d.lock.
func (d *Device) initUSB2P(ctx context.Context) bool {
	if disableUSB2P {
		return false
	}
	// The upgrade rides the legacy USBA protocol, so it runs before the pump.
	if err := d.upgradeToUSB2P(ctx); err != nil {
		log.Printf("%s: usb2p upgrade declined, using legacy protocol: %v\n", driverName, err)
		return false
	}

	d.startPump()

	hello, err := d.usb2pHello(ctx)
	if err != nil {
		log.Printf("%s: usb2p hello failed after upgrade, falling back to legacy: %v\n", driverName, err)
		d.stopPump()
		return false
	}
	if !hello.SupportsVersion() {
		log.Printf("%s: usb2p device protocol versions [%d,%d] do not include %d, falling back to legacy\n",
			driverName, hello.MinVersion, hello.MaxVersion, usb2p.Version)
		d.stopPump()
		return false
	}

	info, err := d.usb2pInfo(ctx)
	if err != nil {
		log.Printf("%s: usb2p info failed after upgrade, falling back to legacy: %v\n", driverName, err)
		d.stopPump()
		return false
	}
	if len(info.Version) == 0 || len(info.DeviceName) == 0 {
		log.Printf("%s: usb2p bad INFO response %+v, falling back to legacy\n", driverName, info)
		d.stopPump()
		return false
	}

	d.usb2pCaps = hello
	d.usb2pMode = true
	log.Printf("%s: usb2p active: device=%q version=%q maxWatches=%d maxSegments=%d maxTxDat=%d\n",
		driverName, info.DeviceName, info.Version, hello.MaxWatches, hello.MaxSegments, hello.MaxTXDATPayload)
	return true
}
