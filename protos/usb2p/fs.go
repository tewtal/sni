package usb2p

import (
	"encoding/binary"
	"fmt"
)

// Filesystem request builders and response parsers. Paths are UTF-8,
// '/'-separated, max MaxPathBytes.

// validatePath rejects paths the device cannot represent (empty unless allowed,
// too long, or containing control/forbidden bytes).
func validatePath(path string, allowEmpty bool) ([]byte, error) {
	b := []byte(path)
	if len(b) == 0 {
		if allowEmpty {
			return b, nil
		}
		return nil, fmt.Errorf("usb2p: path must not be empty")
	}
	if len(b) > MaxPathBytes {
		return nil, fmt.Errorf("usb2p: path too long: %d > %d", len(b), MaxPathBytes)
	}
	for _, c := range b {
		if c < 0x20 || c == ':' || c == '\\' || c == 0 {
			return nil, fmt.Errorf("usb2p: path contains an unsupported byte %#02x", c)
		}
	}
	return b, nil
}

// FOpenRequest builds an FOPEN REQ. mode is a bitwise OR of FMode* flags; share
// of FShare* flags. The RSP payload parses with ParseFOpen.
func FOpenRequest(path string, mode, share uint8, txnID uint32) ([]byte, error) {
	p, err := validatePath(path, false)
	if err != nil {
		return nil, err
	}
	payload := make([]byte, 4+len(p))
	payload[0] = mode
	payload[1] = share
	// reserved u16 @ 2
	copy(payload[4:], p)
	return Encode(Header{Type: TypeREQ, Opcode: OpFOPEN, Space: SpaceFILE, TxnID: txnID}, payload), nil
}

// FOpenInfo is a decoded FOPEN RSP payload.
type FOpenInfo struct {
	Handle   uint32
	Size     uint64
	MtimeFAT uint32
	Attr     uint8
}

// ParseFOpen decodes an FOPEN RSP payload (FopenRspLen bytes):
// handle:u32, size:u64, mtime_fat:u32, attr:u8, reserved[3].
func ParseFOpen(payload []byte) (FOpenInfo, error) {
	var fi FOpenInfo
	if len(payload) != FopenRspLen {
		return fi, fmt.Errorf("usb2p: fopen payload must be %d bytes, got %d", FopenRspLen, len(payload))
	}
	le := binary.LittleEndian
	fi.Handle = le.Uint32(payload[0:])
	fi.Size = le.Uint64(payload[4:])
	fi.MtimeFAT = le.Uint32(payload[12:])
	fi.Attr = payload[16]
	return fi, nil
}

// FReadRequest builds an FREAD REQ: handle:u32, reserved:u32, offset:u64,
// length:u64. The device replies RSP(bytes_to_follow u64) then a DAT stream.
func FReadRequest(handle uint32, offset, length uint64, txnID uint32) []byte {
	payload := make([]byte, 24)
	le := binary.LittleEndian
	le.PutUint32(payload[0:], handle)
	le.PutUint64(payload[8:], offset)
	le.PutUint64(payload[16:], length)
	return Encode(Header{Type: TypeREQ, Opcode: OpFREAD, Space: SpaceFILE, TxnID: txnID}, payload)
}

// FWriteRequest builds an FWRITE REQ with inline data (<= FWriteMaxInline):
// handle:u32, reserved:u32, offset:u64, length:u64, then data.
func FWriteRequest(handle uint32, offset uint64, data []byte, txnID uint32) ([]byte, error) {
	if len(data) > FWriteMaxInline {
		return nil, fmt.Errorf("usb2p: fwrite inline payload exceeds %d bytes", FWriteMaxInline)
	}
	payload := make([]byte, 24+len(data))
	le := binary.LittleEndian
	le.PutUint32(payload[0:], handle)
	le.PutUint64(payload[8:], offset)
	le.PutUint64(payload[16:], uint64(len(data)))
	copy(payload[24:], data)
	return Encode(Header{Type: TypeREQ, Opcode: OpFWRITE, Space: SpaceFILE, TxnID: txnID}, payload), nil
}

// FTruncateRequest builds an FTRUNCATE REQ: handle:u32, reserved:u32, size:u64.
func FTruncateRequest(handle uint32, size uint64, txnID uint32) []byte {
	payload := make([]byte, 16)
	le := binary.LittleEndian
	le.PutUint32(payload[0:], handle)
	le.PutUint64(payload[8:], size)
	return Encode(Header{Type: TypeREQ, Opcode: OpFTRUNCATE, Space: SpaceFILE, TxnID: txnID}, payload)
}

// FSyncRequest / FCloseRequest carry a single u32 handle.
func FSyncRequest(handle, txnID uint32) []byte  { return handlePayload(OpFSYNC, handle, txnID) }
func FCloseRequest(handle, txnID uint32) []byte { return handlePayload(OpFCLOSE, handle, txnID) }

func handlePayload(opcode uint8, handle, txnID uint32) []byte {
	p := make([]byte, 4)
	binary.LittleEndian.PutUint32(p, handle)
	return Encode(Header{Type: TypeREQ, Opcode: opcode, Space: SpaceFILE, TxnID: txnID}, p)
}

// MkdirRequest / UnlinkRequest carry a path.
func MkdirRequest(path string, txnID uint32) ([]byte, error) {
	return pathRequest(OpMKDIR, path, txnID)
}
func UnlinkRequest(path string, txnID uint32) ([]byte, error) {
	return pathRequest(OpUNLINK, path, txnID)
}

func pathRequest(opcode uint8, path string, txnID uint32) ([]byte, error) {
	p, err := validatePath(path, false)
	if err != nil {
		return nil, err
	}
	return Encode(Header{Type: TypeREQ, Opcode: opcode, Space: SpaceFILE, TxnID: txnID}, p), nil
}

// RenameRequest builds a RENAME REQ: old_len:u16, new_len:u16, old, new.
func RenameRequest(oldPath, newPath string, txnID uint32) ([]byte, error) {
	op, err := validatePath(oldPath, false)
	if err != nil {
		return nil, err
	}
	np, err := validatePath(newPath, false)
	if err != nil {
		return nil, err
	}
	payload := make([]byte, 4+len(op)+len(np))
	binary.LittleEndian.PutUint16(payload[0:], uint16(len(op)))
	binary.LittleEndian.PutUint16(payload[2:], uint16(len(np)))
	copy(payload[4:], op)
	copy(payload[4+len(op):], np)
	return Encode(Header{Type: TypeREQ, Opcode: OpRENAME, Space: SpaceFILE, TxnID: txnID}, payload), nil
}

// OpenDirRequest builds an OPENDIR REQ (path); RSP carries a u32 dir handle.
func OpenDirRequest(path string, txnID uint32) ([]byte, error) {
	return pathRequest(OpOPENDIR, path, txnID)
}

// ReadDirRequest builds a READDIR REQ: dir_handle:u32, max_bytes:u32. RSP
// carries bytes_to_follow (u32), then one DAT batch parsed with ParseDirBatch.
func ReadDirRequest(dirHandle, maxBytes, txnID uint32) []byte {
	payload := make([]byte, 8)
	le := binary.LittleEndian
	le.PutUint32(payload[0:], dirHandle)
	le.PutUint32(payload[4:], maxBytes)
	return Encode(Header{Type: TypeREQ, Opcode: OpREADDIR, Space: SpaceFILE, TxnID: txnID}, payload)
}

// CloseDirRequest carries a single u32 dir handle.
func CloseDirRequest(dirHandle, txnID uint32) []byte {
	p := make([]byte, 4)
	binary.LittleEndian.PutUint32(p, dirHandle)
	return Encode(Header{Type: TypeREQ, Opcode: OpCLOSEDIR, Space: SpaceFILE, TxnID: txnID}, p)
}

// ParseU32 decodes a 4-byte little-endian payload (a handle, dir handle, or
// READDIR bytes-to-follow).
func ParseU32(payload []byte) (uint32, error) {
	if len(payload) < 4 {
		return 0, fmt.Errorf("usb2p: u32 payload must be at least 4 bytes, got %d", len(payload))
	}
	return binary.LittleEndian.Uint32(payload), nil
}

// DirEntry is one decoded READDIR batch entry. Name bytes are CP-1252/latin-1.
type DirEntry struct {
	Type     uint8 // 0=file, 1=dir
	Attr     uint8
	Size     uint64
	MtimeFAT uint32
	Name     []byte
}

// IsDir reports whether the entry is a directory.
func (e DirEntry) IsDir() bool { return e.Type == 1 || e.Attr&AttrDIR != 0 }

// ParseDirBatch decodes a READDIR DAT batch into entries. Each entry:
// type:u8, attr:u8, reserved:u16, size:u64, mtime_fat:u32, name_len:u16,
// reserved:u16, name[name_len].
func ParseDirBatch(payload []byte) ([]DirEntry, error) {
	var entries []DirEntry
	le := binary.LittleEndian
	pos := 0
	for pos < len(payload) {
		if pos+ReaddirEntryHdrLen > len(payload) {
			return nil, fmt.Errorf("usb2p: truncated readdir entry header")
		}
		e := DirEntry{
			Type:     payload[pos],
			Attr:     payload[pos+1],
			Size:     le.Uint64(payload[pos+4:]),
			MtimeFAT: le.Uint32(payload[pos+12:]),
		}
		nameLen := int(le.Uint16(payload[pos+16:]))
		pos += ReaddirEntryHdrLen
		if pos+nameLen > len(payload) {
			return nil, fmt.Errorf("usb2p: truncated readdir entry name")
		}
		e.Name = payload[pos : pos+nameLen]
		pos += nameLen
		entries = append(entries, e)
	}
	return entries, nil
}

// StatInfo is a decoded STAT RSP payload.
type StatInfo struct {
	Size     uint64
	MtimeFAT uint32
	Attr     uint8
}

// StatRequest builds a STAT REQ (path); RSP parses with ParseStat.
func StatRequest(path string, txnID uint32) ([]byte, error) {
	return pathRequest(OpSTAT, path, txnID)
}

// ParseStat decodes a STAT RSP payload: size:u64, mtime_fat:u32, attr:u8, rsvd.
func ParseStat(payload []byte) (StatInfo, error) {
	var si StatInfo
	if len(payload) != StatRspLen {
		return si, fmt.Errorf("usb2p: stat payload must be %d bytes, got %d", StatRspLen, len(payload))
	}
	si.Size = binary.LittleEndian.Uint64(payload[0:])
	si.MtimeFAT = binary.LittleEndian.Uint32(payload[8:])
	si.Attr = payload[12]
	return si, nil
}

// StatfsInfo is a decoded STATFS RSP payload.
type StatfsInfo struct {
	TotalBytes uint64
	FreeBytes  uint64
}

// StatfsRequest builds a STATFS REQ; an empty path uses HDR_ONLY.
func StatfsRequest(path string, txnID uint32) ([]byte, error) {
	p, err := validatePath(path, true)
	if err != nil {
		return nil, err
	}
	h := Header{Type: TypeREQ, Opcode: OpSTATFS, Space: SpaceFILE, TxnID: txnID}
	if len(p) == 0 {
		h.Flags = FlagHDR_ONLY
	}
	return Encode(h, p), nil
}

// ParseStatfs decodes a STATFS RSP payload: total_bytes:u64, free_bytes:u64.
func ParseStatfs(payload []byte) (StatfsInfo, error) {
	var fi StatfsInfo
	if len(payload) != StatfsRspLen {
		return fi, fmt.Errorf("usb2p: statfs payload must be %d bytes, got %d", StatfsRspLen, len(payload))
	}
	fi.TotalBytes = binary.LittleEndian.Uint64(payload[0:])
	fi.FreeBytes = binary.LittleEndian.Uint64(payload[8:])
	return fi, nil
}

// BootRequest builds a BOOT REQ carrying a file path (FILE space).
func BootRequest(path string, txnID uint32) ([]byte, error) {
	p, err := validatePath(path, false)
	if err != nil {
		return nil, err
	}
	return Encode(Header{Type: TypeREQ, Opcode: OpBOOT, Space: SpaceFILE, TxnID: txnID}, p), nil
}
