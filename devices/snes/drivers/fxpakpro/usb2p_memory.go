package fxpakpro

import (
	"context"
	"fmt"
	"sni/devices"
	"sni/devices/snes/mapping"
	"sni/protos/sni"
	"sni/protos/usb2p"
	"time"

	"github.com/alttpo/snes/asm"
	"github.com/alttpo/snes/timing"
)

// usb2pRead reads length bytes from space at offset into dst (single-segment
// usb2pReadSegments).
func (d *Device) usb2pRead(ctx context.Context, space uint8, offset uint64, length uint32, dst []byte) error {
	if uint32(len(dst)) < length {
		return fmt.Errorf("usb2p read: dst too small: %d < %d", len(dst), length)
	}
	if length == 0 {
		return nil
	}
	return d.usb2pReadSegments(ctx, space, []usb2p.Segment{{Offset: offset, Length: uint64(length)}}, [][]byte{dst[:length]})
}

// usb2pReadSegments issues one scatter READ over segs and fills dsts in segment
// order. len(dsts) must equal len(segs) and each dst must be sized to its
// segment length. The device replies RSP(total = Σ length) then DAT chunks
// carrying the segments' bytes back-to-back with no per-segment markers, so dsts
// are walked in order as bytes arrive.
func (d *Device) usb2pReadSegments(ctx context.Context, space uint8, segs []usb2p.Segment, dsts [][]byte) error {
	if len(segs) == 0 {
		return nil
	}

	var total uint64
	for _, s := range segs {
		total += s.Length
	}

	txnID := d.usb2pNextTxnID()
	req, err := usb2p.ReadRequest(space, segs, txnID)
	if err != nil {
		return err
	}

	// RSP(total u64), then DAT chunks until LAST.
	var (
		gotRSP      bool
		seg, segPos int
		filled      uint64
	)
	verr := d.usb2pTransact(ctx, req, txnID, func(h usb2p.Header, payload []byte) (bool, error) {
		if !gotRSP {
			if h.Type != usb2p.TypeRSP {
				return false, fmt.Errorf("usb2p read: expected RSP, got type %d", h.Type)
			}
			if h.Status != usb2p.StatusOK {
				return false, fmt.Errorf("usb2p read: device status %s", usb2p.StatusString(h.Status))
			}
			rspTotal, err := usb2p.ParseU64(payload)
			if err != nil {
				return false, fmt.Errorf("usb2p read: bad RSP length: %w", err)
			}
			if rspTotal != total {
				return false, fmt.Errorf("usb2p read: device returned %d bytes, requested %d", rspTotal, total)
			}
			gotRSP = true
			return total == 0, nil
		}
		if h.Type != usb2p.TypeDAT {
			return false, fmt.Errorf("usb2p read: expected DAT, got type %d", h.Type)
		}
		for n := 0; n < len(payload); {
			for seg < len(dsts) && segPos >= len(dsts[seg]) {
				seg++
				segPos = 0
			}
			if seg >= len(dsts) {
				return false, fmt.Errorf("usb2p read: device sent more than %d bytes", total)
			}
			c := copy(dsts[seg][segPos:], payload[n:])
			segPos += c
			n += c
			filled += uint64(c)
		}
		return h.Flags&usb2p.FlagLAST != 0, nil
	})
	if verr != nil {
		return verr
	}
	if filled != total {
		return fmt.Errorf("usb2p read: short read: got %d of %d", filled, total)
	}
	return nil
}

// usb2pWrite writes data to space at offset in one WRITE transaction:
// REQ(rw descriptor) + DAT chunks (LAST on the last) -> RSP(written count u64).
// REQ and all DATs are coalesced into one buffer and sent in a single write.
func (d *Device) usb2pWrite(ctx context.Context, space uint8, offset uint64, data []byte) error {
	txnID := d.usb2pNextTxnID()
	chunk := int(d.usb2pCaps.MaxTXDATPayload)
	if chunk <= 0 {
		chunk = usb2p.MaxTXDATPayload
	}

	desc, err := usb2p.BuildRWDescriptor([]usb2p.Segment{{Offset: offset, Length: uint64(len(data))}})
	if err != nil {
		return err
	}
	nchunks := 0
	if len(data) > 0 {
		nchunks = (len(data) + chunk - 1) / chunk
	}
	buf := make([]byte, 0, (1+nchunks)*usb2p.HeaderWireLen+len(desc)+len(data))
	buf = usb2p.AppendFrame(buf, usb2p.Header{Type: usb2p.TypeREQ, Opcode: usb2p.OpWRITE, Space: space, TxnID: txnID}, desc)

	seq := uint16(1)
	for pos := 0; pos < len(data); {
		end := pos + chunk
		if end > len(data) {
			end = len(data)
		}
		flags := uint16(0)
		if end == len(data) {
			flags = usb2p.FlagLAST
		}
		buf = usb2p.AppendFrame(buf, usb2p.Header{Type: usb2p.TypeDAT, Opcode: usb2p.OpWRITE, Space: space, Flags: flags, TxnID: txnID, Seq: seq}, data[pos:end])
		pos = end
		seq++
	}

	return d.usb2pTransact(ctx, buf, txnID, func(h usb2p.Header, payload []byte) (bool, error) {
		if h.Type != usb2p.TypeRSP {
			return false, fmt.Errorf("usb2p write: expected RSP, got type %d", h.Type)
		}
		if h.Status != usb2p.StatusOK {
			return false, fmt.Errorf("usb2p write: device status %s", usb2p.StatusString(h.Status))
		}
		written, err := usb2p.ParseU64(payload)
		if err != nil {
			return false, fmt.Errorf("usb2p write: bad RSP length: %w", err)
		}
		if written != uint64(len(data)) {
			return false, fmt.Errorf("usb2p write: device wrote %d of %d bytes", written, len(data))
		}
		return true, nil
	})
}

// usb2pPakSpace maps a translated FxPakPro address to a USB2P space and offset:
// top byte 0x01 means CMD space (top byte stripped), otherwise the SNES A-bus.
func usb2pPakSpace(fxAddr uint32) (space uint8, offset uint64) {
	if fxAddr>>24 == 0x01 {
		return usb2p.SpaceCMD, uint64(fxAddr & 0x00_FFFFFF)
	}
	return usb2p.SpaceSNES, uint64(fxAddr)
}

// usb2pMultiReadMemory satisfies MultiReadMemory over USB2P. Consecutive reads
// of the same space are batched into scatter READ transactions of up to
// MaxSegments.
func (d *Device) usb2pMultiReadMemory(
	ctx context.Context,
	reads ...devices.MemoryReadRequest,
) (mrsp []devices.MemoryReadResponse, err error) {
	mrsp = make([]devices.MemoryReadResponse, len(reads))
	spaces := make([]uint8, len(reads))
	offsets := make([]uint64, len(reads))
	for j, read := range reads {
		mrsp[j] = devices.MemoryReadResponse{
			RequestAddress: read.RequestAddress,
			DeviceAddress: devices.AddressTuple{
				AddressSpace:  sni.AddressSpace_FxPakPro,
				MemoryMapping: read.RequestAddress.MemoryMapping,
			},
			Data: make([]byte, read.Size),
		}
		mrsp[j].DeviceAddress.Address, err = mapping.TranslateAddress(read.RequestAddress, sni.AddressSpace_FxPakPro)
		if err != nil {
			return nil, err
		}
		spaces[j], offsets[j] = usb2pPakSpace(mrsp[j].DeviceAddress.Address)
	}

	maxSeg := int(d.usb2pCaps.MaxSegments)
	if maxSeg < 1 {
		maxSeg = 1
	}

	for j := 0; j < len(reads); {
		space := spaces[j]
		k := j
		for k < len(reads) && spaces[k] == space && (k-j) < maxSeg {
			k++
		}
		batch := make([]usb2p.Segment, k-j)
		for i := j; i < k; i++ {
			batch[i-j] = usb2p.Segment{Offset: offsets[i], Length: uint64(reads[i].Size)}
		}
		dsts := make([][]byte, k-j)
		for i := j; i < k; i++ {
			dsts[i-j] = mrsp[i].Data
		}
		if err = d.usb2pReadSegments(ctx, space, batch, dsts); err != nil {
			return nil, err
		}
		j = k
	}
	return mrsp, nil
}

// usb2pMultiWriteMemory satisfies MultiWriteMemory over USB2P. Non-WRAM writes
// go directly via WRITE. WRAM (0xF50000–0xF70000) cannot be written directly on
// the hardware, so it goes through the USB EXE copy-routine trampoline.
func (d *Device) usb2pMultiWriteMemory(
	ctx context.Context,
	writes ...devices.MemoryWriteRequest,
) (mrsp []devices.MemoryWriteResponse, err error) {
	mrsp = make([]devices.MemoryWriteResponse, len(writes))
	for j, write := range writes {
		mrsp[j] = devices.MemoryWriteResponse{
			RequestAddress: write.RequestAddress,
			DeviceAddress: devices.AddressTuple{
				AddressSpace:  sni.AddressSpace_FxPakPro,
				MemoryMapping: write.RequestAddress.MemoryMapping,
			},
			Size: len(write.Data),
		}
		mrsp[j].DeviceAddress.Address, err = mapping.TranslateAddress(write.RequestAddress, sni.AddressSpace_FxPakPro)
		if err != nil {
			return nil, err
		}
	}

	wramWrites := make([]devices.MemoryWriteRequest, 0, len(writes))
	for j := range writes {
		startAddr := mrsp[j].DeviceAddress.Address

		if startAddr >= 0xF50000 && startAddr < 0xF70000 {
			wramWrites = append(wramWrites, devices.MemoryWriteRequest{
				RequestAddress: mrsp[j].DeviceAddress,
				Data:           writes[j].Data,
			})
			continue
		}

		space, offset := usb2pPakSpace(startAddr)
		if err = d.usb2pWrite(ctx, space, offset, writes[j].Data); err != nil {
			return nil, err
		}
	}

	if len(wramWrites) > 0 {
		// usb2pSeq keeps the multi-transaction trampoline atomic against other
		// clients (distinct from the per-write wire lock).
		d.usb2pSeq.Lock()
		err = d.usb2pWriteWRAM(ctx, wramWrites)
		d.usb2pSeq.Unlock()
		if err != nil {
			return nil, err
		}
	}
	return mrsp, nil
}

// usb2pWriteWRAM applies WRAM writes via the USB EXE copy-routine trampoline:
// await USB EXE free, upload a generated 65816 routine to CMD $2C00, await again.
// Repeats until all writes fit through the snescmd buffer.
func (d *Device) usb2pWriteWRAM(ctx context.Context, wramWrites []devices.MemoryWriteRequest) error {
	remaining := wramWrites
	for len(remaining) > 0 {
		var code [512]byte
		a := asm.NewEmitter(code[:], true)
		remaining = GenerateCopyAsm(a, remaining...)
		if debugLog != nil {
			a.WriteTextTo(debugLog.Writer())
		}
		if actual, expected := a.Len(), len(code); actual > expected {
			return fmt.Errorf("fxpakpro: too much WRAM data for the snescmd buffer; %d > %d", actual, expected)
		}

		awaitctx, awaitcancel := context.WithTimeout(ctx, timing.Frame*60*5)

		if ok, err := d.usb2pAwaitUSBEXE(awaitctx); err != nil || !ok {
			awaitcancel()
			if err != nil {
				return fmt.Errorf("fxpakpro: could not acquire USB EXE pre-write: %w", err)
			}
			return fmt.Errorf("fxpakpro: could not acquire USB EXE pre-write")
		}

		if err := d.usb2pWrite(awaitctx, usb2p.SpaceCMD, 0x2C00, code[:a.Len()]); err != nil {
			awaitcancel()
			return fmt.Errorf("fxpakpro: could not write USB EXE routine: %w", err)
		}

		if ok, err := d.usb2pAwaitUSBEXE(awaitctx); err != nil || !ok {
			awaitcancel()
			if err != nil {
				return fmt.Errorf("fxpakpro: could not acquire USB EXE post-write: %w", err)
			}
			return fmt.Errorf("fxpakpro: could not acquire USB EXE post-write")
		}
		awaitcancel()
	}
	return nil
}

// usb2pAwaitUSBEXE polls the USB EXE availability byte at CMD $2C00, returning
// true once it reads 0.
func (d *Device) usb2pAwaitUSBEXE(ctx context.Context) (bool, error) {
	check := make([]byte, 1)
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(time.Second * 5)
	}
	for time.Now().Before(deadline) {
		tmpctx, tmpcancel := context.WithTimeout(ctx, timing.Frame*60)
		err := d.usb2pRead(tmpctx, usb2p.SpaceCMD, 0x2C00, 1, check)
		tmpcancel()
		if err != nil {
			return false, err
		}
		if check[0] == 0 {
			return true, nil
		}
	}
	return false, context.DeadlineExceeded
}
