// Package usb2p is a pure-Go, dependency-free codec for the USB2P wire protocol
// used by the FX Pak Pro / sd2snes framed protocol. SchemaVersion pins the
// firmware protocol schema this codec targets.
//
// The package is transport-agnostic: it turns a Header + payload into wire bytes
// and back, owning no I/O and no state. The SNI fxpakpro driver provides the CDC
// transport and session/mux that drive it.
package usb2p

// Schema / framing identity.
const (
	SchemaVersion = 2

	Magic0 = 'U'
	Magic1 = '2'
	Magic2 = 'P'
	Magic3 = '2'

	Version       = 3
	HeaderLen     = 0x18 // fixed header, CRC excluded
	HeaderCRCLen  = 2
	HeaderWireLen = 0x1A // HeaderLen + HeaderCRCLen
	CRC16Init     = 0xFFFF
)

// Magic is the 4-byte frame magic ("U2P2").
var Magic = []byte{Magic0, Magic1, Magic2, Magic3}

// Negotiated-default caps and limits (the device's HELLO overrides these at
// runtime; do not hardcode them into request sizing — read them from HelloInfo).
const (
	MaxRXPayload         = 0x400
	MaxTXDATPayload      = 0x400
	MaxSegments          = 8
	RWRspLen             = 8
	MaxWatches           = 8
	MaxWatchLen          = 0x40
	MaxWatchContexts     = 4
	WatchDefaultInterval = 4 // ms
	WatchMinInterval     = 1 // ms
	MaxPathBytes         = 0xFF
	MaxOpenFiles         = 1
	MaxOpenDirs          = 1
)

// Message types (header byte @ TypeOffset).
const (
	TypeREQ    = 1
	TypeRSP    = 2
	TypeDAT    = 3
	TypeACK    = 4
	TypeNAK    = 5
	TypeEVENT  = 6
	TypeRESYNC = 7
	TypeCANCEL = 8
)

// Opcodes (header byte @ OpcodeOffset).
const (
	OpREAD         = 0x01
	OpWRITE        = 0x02
	OpFOPEN        = 0x10
	OpFREAD        = 0x11
	OpFWRITE       = 0x12
	OpFTRUNCATE    = 0x13
	OpFSYNC        = 0x14
	OpFCLOSE       = 0x15
	OpSTAT         = 0x16
	OpSETATTR      = 0x17
	OpSETTIMES     = 0x18
	OpOPENDIR      = 0x19
	OpREADDIR      = 0x1A
	OpMKDIR        = 0x1B
	OpUNLINK       = 0x1C
	OpRENAME       = 0x1D
	OpSTATFS       = 0x1E
	OpCLOSEDIR     = 0x1F
	OpRESET        = 0x30
	OpMENU_RESET   = 0x31
	OpBOOT         = 0x32
	OpPOWER_CYCLE  = 0x33
	OpINFO         = 0x34
	OpTIME         = 0x35
	OpWATCH_ADD    = 0x40
	OpWATCH_REMOVE = 0x41
	OpWATCH_CLEAR  = 0x42
	OpHELLO        = 0x70
	OpACK          = 0x71
	OpNAK          = 0x72
	OpRESYNC       = 0x73
	OpCANCEL       = 0x74
)

// Address spaces (header byte @ SpaceOffset).
const (
	SpaceFILE   = 0
	SpaceSNES   = 1
	SpaceMSU    = 2
	SpaceCMD    = 3
	SpaceCONFIG = 4
	SpaceCFG    = 5
)

// Status codes (header byte @ StatusOffset; device reply outcome).
const (
	StatusOK               = 0x00
	StatusEMSGSIZE         = 0x01
	StatusERANGE           = 0x02
	StatusENOENT           = 0x03
	StatusEACCES           = 0x04
	StatusEBUSY            = 0x05
	StatusENFILE           = 0x06
	StatusEUNREPRESENTABLE = 0x07
	StatusEBADHDR          = 0x08
	StatusEQUEUEFULL       = 0x09
	StatusECANCELLED       = 0x0A
	StatusETIMEDOUT        = 0x0B
	StatusEINVAL           = 0x0C
	StatusEUNSUPPORTED     = 0x0D
	StatusEBADSTATE        = 0x0E
	StatusWATCH_DROPPED    = 0x0F
	StatusEIO              = 0x10
	StatusEBADF            = 0x11
)

// Flags (header u16 @ FlagsOffset).
const (
	FlagLAST     = 0x10
	FlagINITIAL  = 0x20
	FlagHDR_ONLY = 0x40
)

// Capability bits (HELLO capabilities u32).
const (
	CapHeaderCRC       = 1
	CapACKNAKResync    = 2
	CapMaxOutstanding1 = 4
)

// FAT attributes (file/dir entries).
const (
	AttrRDO = 0x01
	AttrHID = 0x02
	AttrSYS = 0x04
	AttrDIR = 0x10
	AttrARC = 0x20
)

// File open modes.
const (
	FModeRead         = 0x01
	FModeWrite        = 0x02
	FModeCreateNew    = 0x04
	FModeCreateAlways = 0x08
	FModeOpenAlways   = 0x10
)

// File sharing.
const (
	FShareRead  = 0x01
	FShareWrite = 0x02
)

// Header field offsets within the fixed 0x18-byte header.
const (
	HdrMagicOffset     = 0x00
	HdrMagicSize       = 4
	HdrVersionOffset   = 0x04
	HdrHeaderLenOffset = 0x05
	HdrTypeOffset      = 0x06
	HdrOpcodeOffset    = 0x07
	HdrSpaceOffset     = 0x08
	HdrStatusOffset    = 0x09
	HdrFlagsOffset     = 0x0A
	HdrTxnIDOffset     = 0x0C
	HdrSeqOffset       = 0x10
	HdrLengthOffset    = 0x12
	HdrReservedOffset  = 0x14
)

// HELLO payload field offsets (payload is 0x18 bytes).
const (
	HelloPayloadLen                 = 0x18
	HelloMinVersionOffset           = 0x00
	HelloMaxVersionOffset           = 0x02
	HelloCapabilitiesOffset         = 0x04
	HelloMaxRXMessagePayloadOffset  = 0x08
	HelloMaxTXDATPayloadOffset      = 0x0A
	HelloMaxOutstandingTxnsOffset   = 0x0C
	HelloMaxOpenFilesOffset         = 0x0D
	HelloMaxWatchesOffset           = 0x0E
	HelloMaxWatchBytesPerTickOffset = 0x0F
	HelloMaxEventBytesPerTickOffset = 0x10
	HelloMaxEventBurstOffset        = 0x12
	HelloMaxSegmentsOffset          = 0x13
)

// INFO RSP payload layout: a 16-byte fixed prefix (firmware version,
// feature/config flags) followed by three NUL-terminated strings.
const (
	InfoFwVerOffset      = 0x00  // u32 firmware version (CONFIG_FWVER)
	InfoFeaturesOffset   = 0x04  // u16 current_features
	InfoCfgFlagsOffset   = 0x06  // u16 cfg_flags (ingame hook/savestate)
	InfoCurrentRomOffset = 0x10  // current_rom[InfoCurrentRomLen]
	InfoVersionOffset    = 0x100 // version[InfoVersionLen]
	InfoDeviceNameOffset = 0x140 // device_name[InfoDeviceNameLen]
)

// Fixed response/payload lengths.
const (
	InfoPayloadLen      = 0x180
	InfoCurrentRomLen   = 0xF0
	InfoVersionLen      = 0x40
	InfoDeviceNameLen   = 0x40
	TimeRspLen          = 8
	StatRspLen          = 0x10
	StatfsRspLen        = 0x10
	FopenRspLen         = 0x14
	WatchIDLen          = 4
	WatchEventBaseLen   = 0x18
	WatchDroppedLen     = 8
	WatchContextDescLen = 0x0C
	ReaddirEntryHdrLen  = 0x14
	OpendirRspLen       = 4
	FWriteMaxInline     = 0x3E8
)
