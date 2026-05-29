package devices

import (
	"context"
	"io"
	"net/url"
	"sni/protos/sni"
)

type Driver interface {
	Kind() string

	// Detect any present devices
	Detect() ([]DeviceDescriptor, error)

	Device(uri *url.URL) AutoCloseableDevice

	DeviceKey(uri *url.URL) string

	DisconnectAll()

	HasCapabilities(capabilities ...sni.DeviceCapability) (bool, error)
}

type DeviceDescriptor struct {
	Uri                 url.URL
	DisplayName         string
	Kind                string
	Capabilities        []sni.DeviceCapability
	DefaultAddressSpace sni.AddressSpace
	System              string
}

// Device acts as an exclusive-access gateway to the subsystems of the SNES device
type Device interface {
	io.Closer
	DeviceControl
	DeviceMemory

	IsClosed() bool
}

type DeviceMemory interface {
	RequiresMemoryMappingForAddressSpace(ctx context.Context, addressSpace sni.AddressSpace) (bool, error)
	RequiresMemoryMappingForAddress(ctx context.Context, address AddressTuple) (bool, error)
	MultiReadMemory(ctx context.Context, reads ...MemoryReadRequest) ([]MemoryReadResponse, error)
	MultiWriteMemory(ctx context.Context, writes ...MemoryWriteRequest) ([]MemoryWriteResponse, error)
}

type MemoryReadRequest struct {
	RequestAddress AddressTuple

	Size int
}

type MemoryReadResponse struct {
	RequestAddress AddressTuple
	DeviceAddress  AddressTuple

	Data []byte
}

type MemoryWriteRequest struct {
	RequestAddress AddressTuple

	Data []byte
}

type MemoryWriteResponse struct {
	RequestAddress AddressTuple
	DeviceAddress  AddressTuple

	Size int
}

type DeviceControl interface {
	ResetSystem(ctx context.Context) error
	ResetToMenu(ctx context.Context) error

	PauseUnpause(ctx context.Context, pausedState bool) (bool, error)
	PauseToggle(ctx context.Context) error
}

type DeviceFilesystem interface {
	ReadDirectory(ctx context.Context, path string) ([]DirEntry, error)
	MakeDirectory(ctx context.Context, path string) error
	RemoveFile(ctx context.Context, path string) error
	RenameFile(ctx context.Context, path, newFilename string) error
	PutFile(ctx context.Context, path string, size uint32, r io.Reader, progress ProgressReportFunc) (n uint32, err error)
	GetFile(ctx context.Context, path string, w io.Writer, sizeReceived SizeReceivedFunc, progress ProgressReportFunc) (size uint32, err error)
	BootFile(ctx context.Context, path string) error
}

type DirEntry struct {
	Name string
	Type sni.DirEntryType
}

type ProgressReportFunc func(current uint32, total uint32)
type SizeReceivedFunc func(size uint32)

type DeviceInfo interface {
	FetchFields(ctx context.Context, fields ...sni.Field) (values []string, err error)
}

type DeviceNWA interface {
	NWACommand(ctx context.Context, cmd string, args string, binaryArg []byte) (asciiReply []map[string]string, binaryReply []byte, err error)
}

// MemoryWatchRequest describes one memory range to watch for changes, plus
// optional context reads captured with each trigger.
type MemoryWatchRequest struct {
	Address    AddressTuple
	Size       uint16
	IntervalMs uint16
	Initial    bool
	Contexts   []MemoryWatchContext
}

type MemoryWatchContext struct {
	Address AddressTuple
	Size    uint16
}

// MemoryWatchEvent is one device-pushed memory-change event delivered to the
// stream. WatchIndex indexes into the request's watches slice. A pure
// backpressure report (Coalesced/Dropped > 0 with empty Data) may also arrive.
type MemoryWatchEvent struct {
	WatchIndex int
	Tick       uint64
	Sequence   uint32
	Data       []byte
	Contexts   [][]byte
	Coalesced  uint32
	Dropped    uint32
}

// DeviceMemoryWatch is an optional capability: devices that can push
// memory-change events (e.g. USB2P watches) implement it. WatchMemory registers
// the watches and blocks, invoking deliver for each event until ctx is
// cancelled, then removes exactly these watches.
type DeviceMemoryWatch interface {
	WatchMemory(ctx context.Context, deliver func(MemoryWatchEvent) error, watches ...MemoryWatchRequest) error
}

// RawFrameSink receives device frames and frame-level errors for one raw
// session. Returning an error from either terminates the session.
type RawFrameSink interface {
	Frame(frame []byte) error
	Error(message string) error
}

// DeviceRawFrame is an optional capability for devices that can multiplex raw
// protocol frames (e.g. USB2P). RawFrame blocks for the stream's lifetime,
// forwarding frames from incoming to the device and device frames to sink.
// onOpen is invoked once with the protocol id and negotiated limits before any
// frames flow. It returns when ctx is cancelled, incoming is closed, or a
// sink/transport error occurs.
type DeviceRawFrame interface {
	RawFrame(
		ctx context.Context,
		onOpen func(protocol string, limits map[string]uint32) error,
		incoming <-chan []byte,
		sink RawFrameSink,
	) error
}
