package usb2p

import (
	"encoding/binary"
	"fmt"
)

// Segment is one (offset, length) range in a READ/WRITE scatter-gather
// descriptor.
type Segment struct {
	Offset uint64
	Length uint64
}

// BuildRWDescriptor packs a segmented READ/WRITE descriptor:
//
//	segment_count:u16, reserved:u16=0, then {offset:u64, length:u64} per segment.
//
// It rejects an empty list or more than MaxSegments segments.
func BuildRWDescriptor(segs []Segment) ([]byte, error) {
	if len(segs) == 0 {
		return nil, fmt.Errorf("usb2p: rw descriptor needs at least one segment")
	}
	if len(segs) > MaxSegments {
		return nil, fmt.Errorf("usb2p: too many segments: %d > %d", len(segs), MaxSegments)
	}
	out := make([]byte, 4+len(segs)*16)
	binary.LittleEndian.PutUint16(out[0:], uint16(len(segs)))
	// reserved u16 @ 2 stays zero.
	pos := 4
	for _, s := range segs {
		binary.LittleEndian.PutUint64(out[pos:], s.Offset)
		binary.LittleEndian.PutUint64(out[pos+8:], s.Length)
		pos += 16
	}
	return out, nil
}
