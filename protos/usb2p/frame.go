package usb2p

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Header is the decoded fixed USB2P frame header (the 0x18 bytes preceding the
// 2-byte CRC).
type Header struct {
	Type   uint8
	Opcode uint8
	Space  uint8
	Status uint8
	Flags  uint16
	TxnID  uint32
	Seq    uint16
	Length uint16 // payload length; Encode derives it from the payload
}

// Errors returned by Decode. They are sentinel values so callers (e.g. the
// session mux) can distinguish a recoverable framing error from a short read.
var (
	ErrTruncatedHeader  = errors.New("usb2p: truncated header")
	ErrBadMagic         = errors.New("usb2p: bad frame magic")
	ErrBadVersion       = errors.New("usb2p: bad version or header length")
	ErrReservedNonZero  = errors.New("usb2p: reserved bytes are non-zero")
	ErrBadCRC           = errors.New("usb2p: bad header crc")
	ErrTruncatedPayload = errors.New("usb2p: truncated payload")
)

// Encode serializes a header + payload into a complete wire frame (0x18 header +
// 2-byte CRC + payload). The header's Length field is ignored; the payload's
// actual length is written.
func Encode(h Header, payload []byte) []byte {
	return AppendFrame(make([]byte, 0, HeaderWireLen+len(payload)), h, payload)
}

// AppendFrame appends one complete wire frame (header + CRC + payload) to dst
// and returns the extended slice, in the same encoding as Encode. It lets a
// caller pack several frames (e.g. a WRITE REQ and its DAT chunks) into one
// buffer for a single transport write.
func AppendFrame(dst []byte, h Header, payload []byte) []byte {
	start := len(dst)
	dst = append(dst, make([]byte, HeaderWireLen+len(payload))...)
	frame := dst[start:]
	fixed := frame[:HeaderLen]

	copy(fixed[HdrMagicOffset:], Magic)
	fixed[HdrVersionOffset] = Version
	fixed[HdrHeaderLenOffset] = HeaderLen
	fixed[HdrTypeOffset] = h.Type
	fixed[HdrOpcodeOffset] = h.Opcode
	fixed[HdrSpaceOffset] = h.Space
	fixed[HdrStatusOffset] = h.Status
	binary.LittleEndian.PutUint16(fixed[HdrFlagsOffset:], h.Flags)
	binary.LittleEndian.PutUint32(fixed[HdrTxnIDOffset:], h.TxnID)
	binary.LittleEndian.PutUint16(fixed[HdrSeqOffset:], h.Seq)
	binary.LittleEndian.PutUint16(fixed[HdrLengthOffset:], uint16(len(payload)))
	// reserved (4 bytes @ 0x14) stays zero.

	binary.LittleEndian.PutUint16(frame[HeaderLen:], CRC16(fixed))
	copy(frame[HeaderWireLen:], payload)
	return dst
}

// Decode parses a complete wire frame, validating magic, version, reserved
// bytes, and the header CRC. It returns the header, the payload (a sub-slice of
// frame — copy it to retain past the next read), and the total bytes consumed
// (HeaderWireLen + payload length).
func Decode(frame []byte) (Header, []byte, int, error) {
	var h Header
	if len(frame) < HeaderWireLen {
		return h, nil, 0, ErrTruncatedHeader
	}
	fixed := frame[:HeaderLen]
	if string(fixed[HdrMagicOffset:HdrMagicOffset+HdrMagicSize]) != string(Magic) {
		return h, nil, 0, fmt.Errorf("%w: %x", ErrBadMagic, fixed[:HdrMagicSize])
	}
	if fixed[HdrVersionOffset] != Version || fixed[HdrHeaderLenOffset] != HeaderLen {
		return h, nil, 0, ErrBadVersion
	}
	if binary.LittleEndian.Uint32(fixed[HdrReservedOffset:]) != 0 {
		return h, nil, 0, ErrReservedNonZero
	}
	gotCRC := binary.LittleEndian.Uint16(frame[HeaderLen:])
	wantCRC := CRC16(fixed)
	if gotCRC != wantCRC {
		return h, nil, 0, fmt.Errorf("%w: got %#04x want %#04x", ErrBadCRC, gotCRC, wantCRC)
	}

	length := binary.LittleEndian.Uint16(fixed[HdrLengthOffset:])
	end := HeaderWireLen + int(length)
	if len(frame) < end {
		return h, nil, 0, ErrTruncatedPayload
	}

	h = Header{
		Type:   fixed[HdrTypeOffset],
		Opcode: fixed[HdrOpcodeOffset],
		Space:  fixed[HdrSpaceOffset],
		Status: fixed[HdrStatusOffset],
		Flags:  binary.LittleEndian.Uint16(fixed[HdrFlagsOffset:]),
		TxnID:  binary.LittleEndian.Uint32(fixed[HdrTxnIDOffset:]),
		Seq:    binary.LittleEndian.Uint16(fixed[HdrSeqOffset:]),
		Length: length,
	}
	return h, frame[HeaderWireLen:end], end, nil
}

// PayloadLen reads the declared payload length from a (possibly header-only)
// buffer that contains at least the fixed header. A frame reader uses this to
// learn how many more bytes to read after the 0x1A-byte header+CRC prefix.
// It does not validate magic or CRC — call Decode for that.
func PayloadLen(headerBytes []byte) (int, error) {
	if len(headerBytes) < HeaderLen {
		return 0, ErrTruncatedHeader
	}
	return int(binary.LittleEndian.Uint16(headerBytes[HdrLengthOffset:])), nil
}

// FrameTxnID reads the txn_id field from an already-encoded frame. Useful for a
// router that builds a frame via a request helper (which embeds its own txn_id)
// and needs to register the pending transaction under the same id.
func FrameTxnID(frame []byte) (uint32, error) {
	if len(frame) < HeaderLen {
		return 0, ErrTruncatedHeader
	}
	return binary.LittleEndian.Uint32(frame[HdrTxnIDOffset:]), nil
}

// WithTxnID returns a copy of an encoded frame with its txn_id field rewritten
// and the header CRC recomputed (txn_id is inside the CRC-covered header). Used
// by a multiplexer to remap a client's transaction id into its own namespace.
// If the input is too short to contain a header, it is returned unchanged.
func WithTxnID(frame []byte, txnID uint32) []byte {
	if len(frame) < HeaderWireLen {
		return frame
	}
	out := append([]byte(nil), frame...)
	binary.LittleEndian.PutUint32(out[HdrTxnIDOffset:], txnID)
	binary.LittleEndian.PutUint16(out[HeaderLen:], CRC16(out[:HeaderLen]))
	return out
}

// HeaderOnly builds a frame with no payload and the HDR_ONLY flag set, for
// requests like HELLO/INFO/RESET/WATCH_CLEAR that carry no body.
func HeaderOnly(msgType, opcode uint8, txnID uint32, space uint8) []byte {
	return Encode(Header{
		Type:   msgType,
		Opcode: opcode,
		Space:  space,
		Flags:  FlagHDR_ONLY,
		TxnID:  txnID,
	}, nil)
}
