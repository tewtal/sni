package usb2p

import (
	"encoding/binary"
	"fmt"
)

// HelloInfo holds the device-negotiated capabilities returned in a HELLO RSP
// payload. Honor these at runtime in preference to the compile-time Max*
// constants.
type HelloInfo struct {
	MinVersion           uint16
	MaxVersion           uint16
	Capabilities         uint32
	MaxRXMessagePayload  uint16
	MaxTXDATPayload      uint16
	MaxOutstandingTxns   uint8
	MaxOpenFiles         uint8
	MaxWatches           uint8
	MaxWatchBytesPerTick uint8
	MaxEventBytesPerTick uint16
	MaxEventBurst        uint8
	MaxSegments          uint8
}

// ParseHello decodes a HELLO RSP payload (HelloPayloadLen bytes).
func ParseHello(payload []byte) (HelloInfo, error) {
	var h HelloInfo
	if len(payload) < HelloPayloadLen {
		return h, fmt.Errorf("usb2p: hello payload too short: %d < %d", len(payload), HelloPayloadLen)
	}
	le := binary.LittleEndian
	h.MinVersion = le.Uint16(payload[HelloMinVersionOffset:])
	h.MaxVersion = le.Uint16(payload[HelloMaxVersionOffset:])
	h.Capabilities = le.Uint32(payload[HelloCapabilitiesOffset:])
	h.MaxRXMessagePayload = le.Uint16(payload[HelloMaxRXMessagePayloadOffset:])
	h.MaxTXDATPayload = le.Uint16(payload[HelloMaxTXDATPayloadOffset:])
	h.MaxOutstandingTxns = payload[HelloMaxOutstandingTxnsOffset]
	h.MaxOpenFiles = payload[HelloMaxOpenFilesOffset]
	h.MaxWatches = payload[HelloMaxWatchesOffset]
	h.MaxWatchBytesPerTick = payload[HelloMaxWatchBytesPerTickOffset]
	h.MaxEventBytesPerTick = le.Uint16(payload[HelloMaxEventBytesPerTickOffset:])
	h.MaxEventBurst = payload[HelloMaxEventBurstOffset]
	h.MaxSegments = payload[HelloMaxSegmentsOffset]
	return h, nil
}

// SupportsVersion reports whether the protocol Version this codec implements
// falls within the device's advertised [MinVersion, MaxVersion] range.
func (h HelloInfo) SupportsVersion() bool {
	return h.MinVersion <= Version && Version <= h.MaxVersion
}
