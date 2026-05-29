package usb2p

import (
	"encoding/binary"
	"fmt"
)

// --- Memory READ/WRITE -----------------------------------------------------

// ReadRequest builds the REQ frame for a scatter READ over the given segments.
// The device replies RSP(total length u64) then DAT chunks.
func ReadRequest(space uint8, segs []Segment, txnID uint32) ([]byte, error) {
	desc, err := BuildRWDescriptor(segs)
	if err != nil {
		return nil, err
	}
	return Encode(Header{Type: TypeREQ, Opcode: OpREAD, Space: space, TxnID: txnID}, desc), nil
}

// WriteRequest builds the REQ frame for a WRITE over the given segments
// (descriptor only; the DAT chunks carrying the bytes follow).
func WriteRequest(space uint8, segs []Segment, txnID uint32) ([]byte, error) {
	desc, err := BuildRWDescriptor(segs)
	if err != nil {
		return nil, err
	}
	return Encode(Header{Type: TypeREQ, Opcode: OpWRITE, Space: space, TxnID: txnID}, desc), nil
}

// DATFrame builds one DAT chunk for a host->device WRITE (or any DAT-carrying
// transfer). last sets the LAST flag on the final chunk.
func DATFrame(opcode, space uint8, txnID uint32, seq uint16, data []byte, last bool) []byte {
	var flags uint16
	if last {
		flags = FlagLAST
	}
	return Encode(Header{Type: TypeDAT, Opcode: opcode, Space: space, Flags: flags, TxnID: txnID, Seq: seq}, data)
}

// ParseU64 decodes an 8-byte little-endian payload (READ total length, WRITE
// written count, etc.).
func ParseU64(payload []byte) (uint64, error) {
	if len(payload) != RWRspLen {
		return 0, fmt.Errorf("usb2p: u64 payload must be %d bytes, got %d", RWRspLen, len(payload))
	}
	return binary.LittleEndian.Uint64(payload), nil
}

// --- Control / info --------------------------------------------------------

// InfoRequest builds the INFO REQ (header-only). The RSP payload is
// InfoPayloadLen bytes; parse with ParseInfo.
func InfoRequest(txnID uint32) []byte {
	return HeaderOnly(TypeREQ, OpINFO, txnID, SpaceFILE)
}

// Info is the decoded INFO RSP payload.
type Info struct {
	FirmwareVersion uint32 // firmware version number (CONFIG_FWVER)
	Features        uint16 // current_features flags
	CfgFlags        uint16 // config flags (ingame hook/savestate)
	CurrentROM      string
	Version         string // firmware version string (CONFIG_VERSION)
	DeviceName      string
}

// ParseInfo decodes an INFO RSP payload: a 16-byte prefix — fwver:u32,
// features:u16, cfg_flags:u16, reserved[8] — then current_rom@0x10[0xF0],
// version@0x100[0x40], device_name@0x140[0x40], each a NUL-terminated string.
func ParseInfo(payload []byte) (Info, error) {
	var in Info
	if len(payload) < InfoPayloadLen {
		return in, fmt.Errorf("usb2p: info payload too short: %d < %d", len(payload), InfoPayloadLen)
	}
	le := binary.LittleEndian
	in.FirmwareVersion = le.Uint32(payload[InfoFwVerOffset:])
	in.Features = le.Uint16(payload[InfoFeaturesOffset:])
	in.CfgFlags = le.Uint16(payload[InfoCfgFlagsOffset:])
	in.CurrentROM = cstr(payload[InfoCurrentRomOffset : InfoCurrentRomOffset+InfoCurrentRomLen])
	in.Version = cstr(payload[InfoVersionOffset : InfoVersionOffset+InfoVersionLen])
	in.DeviceName = cstr(payload[InfoDeviceNameOffset : InfoDeviceNameOffset+InfoDeviceNameLen])
	return in, nil
}

// ResetRequest / MenuResetRequest / BootRequest / PowerCycleRequest are
// header-only control commands.
func ResetRequest(txnID uint32) []byte { return HeaderOnly(TypeREQ, OpRESET, txnID, SpaceSNES) }
func MenuResetRequest(txnID uint32) []byte {
	return HeaderOnly(TypeREQ, OpMENU_RESET, txnID, SpaceSNES)
}
func PowerCycleRequest(txnID uint32) []byte {
	return HeaderOnly(TypeREQ, OpPOWER_CYCLE, txnID, SpaceSNES)
}

// TimeGetRequest builds a header-only TIME REQ; the RSP carries a u64 BCD time.
func TimeGetRequest(txnID uint32) []byte { return HeaderOnly(TypeREQ, OpTIME, txnID, SpaceFILE) }

// TimeSetRequest builds a TIME REQ carrying the BCD time to set.
func TimeSetRequest(txnID uint32, bcdTime uint64) []byte {
	p := make([]byte, 8)
	binary.LittleEndian.PutUint64(p, bcdTime)
	return Encode(Header{Type: TypeREQ, Opcode: OpTIME, Space: SpaceFILE, TxnID: txnID}, p)
}

// --- Watches ---------------------------------------------------------------

// WatchContext is an extra read fetched alongside a watch trigger.
type WatchContext struct {
	Space  uint8
	Offset uint64
	Length uint16
}

// WatchAddRequest builds a WATCH_ADD REQ. Payload layout:
//
//	offset:u64, length:u16, interval_ms:u16, context_count:u8, reserved[3]=0,
//	then per context {space:u8, reserved:u8, length:u16, offset:u64}.
//
// initial sets the INITIAL flag (emit one event immediately). The RSP carries a
// u32 watch_id (ParseWatchID).
func WatchAddRequest(space uint8, offset uint64, length, intervalMs uint16, initial bool, contexts []WatchContext, txnID uint32) ([]byte, error) {
	if len(contexts) > MaxWatchContexts {
		return nil, fmt.Errorf("usb2p: too many watch contexts: %d > %d", len(contexts), MaxWatchContexts)
	}
	var flags uint16
	if initial {
		flags = FlagINITIAL
	}
	payload := make([]byte, 16+len(contexts)*WatchContextDescLen)
	binary.LittleEndian.PutUint64(payload[0:], offset)
	binary.LittleEndian.PutUint16(payload[8:], length)
	binary.LittleEndian.PutUint16(payload[10:], intervalMs)
	payload[12] = uint8(len(contexts))
	// reserved[3] @ 13..16 stays zero.
	pos := 16
	for _, c := range contexts {
		payload[pos] = c.Space
		// reserved u8 @ pos+1 stays zero.
		binary.LittleEndian.PutUint16(payload[pos+2:], c.Length)
		binary.LittleEndian.PutUint64(payload[pos+4:], c.Offset)
		pos += WatchContextDescLen
	}
	return Encode(Header{Type: TypeREQ, Opcode: OpWATCH_ADD, Space: space, Flags: flags, TxnID: txnID}, payload), nil
}

// WatchRemoveRequest builds a WATCH_REMOVE REQ for a single device-global
// watch_id.
func WatchRemoveRequest(watchID, txnID uint32) []byte {
	p := make([]byte, 4)
	binary.LittleEndian.PutUint32(p, watchID)
	return Encode(Header{Type: TypeREQ, Opcode: OpWATCH_REMOVE, TxnID: txnID}, p)
}

// WatchClearRequest builds a header-only WATCH_CLEAR REQ.
//
// WARNING: WATCH_CLEAR removes ALL watches on the device, not just one client's.
// A multiplexer must never use this to clean up a single client — remove that
// client's own IDs with WatchRemoveRequest instead.
func WatchClearRequest(txnID uint32) []byte {
	return HeaderOnly(TypeREQ, OpWATCH_CLEAR, txnID, SpaceFILE)
}

// ParseWatchID decodes the u32 watch_id from a WATCH_ADD RSP payload.
func ParseWatchID(payload []byte) (uint32, error) {
	if len(payload) != WatchIDLen {
		return 0, fmt.Errorf("usb2p: watch id payload must be %d bytes, got %d", WatchIDLen, len(payload))
	}
	return binary.LittleEndian.Uint32(payload), nil
}

// WatchContextData is a context read returned with a watch event.
type WatchContextData struct {
	Space  uint8
	Offset uint64
	Length uint16
	Data   []byte
}

// WatchEvent is a decoded EVENT-frame watch trigger.
type WatchEvent struct {
	WatchID  uint16
	EventSeq uint32
	Tick     uint32
	Offset   uint64
	Length   uint16
	Data     []byte
	Contexts []WatchContextData
}

// ParseWatchEvent decodes an EVENT frame's watch-trigger payload. Base layout:
//
//	watch_id:u16, context_count:u8, reserved:u8, event_seq:u32, tick:u32,
//	offset:u64, length:u16, reserved:u16, then data[length], then per context
//	{space:u8, reserved:u8, length:u16, offset:u64, data[length]}.
//
// The returned slices alias payload; copy them if retaining past the next read.
func ParseWatchEvent(payload []byte) (WatchEvent, error) {
	var ev WatchEvent
	if len(payload) < WatchEventBaseLen {
		return ev, fmt.Errorf("usb2p: truncated watch event: %d < %d", len(payload), WatchEventBaseLen)
	}
	le := binary.LittleEndian
	ev.WatchID = le.Uint16(payload[0:])
	contextCount := payload[2]
	// reserved u8 @ 3
	ev.EventSeq = le.Uint32(payload[4:])
	ev.Tick = le.Uint32(payload[8:])
	ev.Offset = le.Uint64(payload[12:])
	ev.Length = le.Uint16(payload[20:])
	// reserved u16 @ 22

	pos := WatchEventBaseLen
	end := pos + int(ev.Length)
	if len(payload) < end {
		return ev, fmt.Errorf("usb2p: watch event data truncated: have %d want %d", len(payload), end)
	}
	ev.Data = payload[pos:end]
	pos = end

	for i := uint8(0); i < contextCount; i++ {
		if len(payload) < pos+WatchContextDescLen {
			return ev, fmt.Errorf("usb2p: truncated watch context descriptor")
		}
		c := WatchContextData{
			Space:  payload[pos],
			Length: le.Uint16(payload[pos+2:]),
			Offset: le.Uint64(payload[pos+4:]),
		}
		pos += WatchContextDescLen
		cend := pos + int(c.Length)
		if len(payload) < cend {
			return ev, fmt.Errorf("usb2p: truncated watch context data")
		}
		c.Data = payload[pos:cend]
		pos = cend
		ev.Contexts = append(ev.Contexts, c)
	}
	return ev, nil
}

// WatchDropped is a decoded WATCH_DROPPED overrun report (carried by an EVENT
// whose header Status == StatusWATCH_DROPPED; watch_id and txn_id are 0).
type WatchDropped struct {
	CoalescedCount uint32
	DroppedCount   uint32
}

// ParseWatchDropped decodes a WATCH_DROPPED EVENT payload.
func ParseWatchDropped(payload []byte) (WatchDropped, error) {
	var d WatchDropped
	if len(payload) != WatchDroppedLen {
		return d, fmt.Errorf("usb2p: watch dropped payload must be %d bytes, got %d", WatchDroppedLen, len(payload))
	}
	d.CoalescedCount = binary.LittleEndian.Uint32(payload[0:])
	d.DroppedCount = binary.LittleEndian.Uint32(payload[4:])
	return d, nil
}

// cstr returns the NUL-terminated prefix of b as a string.
func cstr(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
