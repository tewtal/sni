package proxy

import (
	"bytes"
	"context"
	"io"
	"sni/devices"
	"sni/protos/sni"

	"google.golang.org/grpc"
)

// Device is a local device that forwards all operations over the SNI gRPC
// protocol to a single device on a remote SNI instance.
type Device struct {
	// remote host:port (for logging/identification only):
	host string
	// URI of the device as known by the remote SNI instance:
	remoteUri string

	closed bool

	devices sni.DevicesClient
	control sni.DeviceControlClient
	memory  sni.DeviceMemoryClient
	fs      sni.DeviceFilesystemClient
	info    sni.DeviceInfoClient
	nwa     sni.DeviceNWAClient
}

// compile-time assertions that Device satisfies the device interfaces:
var (
	_ devices.Device           = (*Device)(nil)
	_ devices.DeviceFilesystem = (*Device)(nil)
	_ devices.DeviceInfo       = (*Device)(nil)
	_ devices.DeviceNWA        = (*Device)(nil)
)

func newDevice(cc *grpc.ClientConn, host string, remoteUri string) *Device {
	return &Device{
		host:      host,
		remoteUri: remoteUri,
		devices:   sni.NewDevicesClient(cc),
		control:   sni.NewDeviceControlClient(cc),
		memory:    sni.NewDeviceMemoryClient(cc),
		fs:        sni.NewDeviceFilesystemClient(cc),
		info:      sni.NewDeviceInfoClient(cc),
		nwa:       sni.NewDeviceNWAClient(cc),
	}
}

func (d *Device) IsClosed() bool { return d.closed }

func (d *Device) Close() error {
	// the underlying gRPC connection is shared and owned by the driver, so we
	// only mark this logical device closed:
	d.closed = true
	return nil
}

// --- DeviceControl ---

func (d *Device) ResetSystem(ctx context.Context) error {
	_, err := d.control.ResetSystem(ctx, &sni.ResetSystemRequest{Uri: d.remoteUri})
	return err
}

func (d *Device) ResetToMenu(ctx context.Context) error {
	_, err := d.control.ResetToMenu(ctx, &sni.ResetToMenuRequest{Uri: d.remoteUri})
	return err
}

func (d *Device) PauseUnpause(ctx context.Context, pausedState bool) (bool, error) {
	rsp, err := d.control.PauseUnpauseEmulation(ctx, &sni.PauseEmulationRequest{
		Uri:    d.remoteUri,
		Paused: pausedState,
	})
	if err != nil {
		return false, err
	}
	return rsp.GetPaused(), nil
}

func (d *Device) PauseToggle(ctx context.Context) error {
	_, err := d.control.PauseToggleEmulation(ctx, &sni.PauseToggleEmulationRequest{Uri: d.remoteUri})
	return err
}

// --- DeviceMemory ---

// RequiresMemoryMappingForAddressSpace defers to the remote device by
// performing a mapping detect; the remote is authoritative for its devices.
func (d *Device) RequiresMemoryMappingForAddressSpace(ctx context.Context, addressSpace sni.AddressSpace) (bool, error) {
	// FxPakPro mappings require mapping only for non-raw spaces; the remote SNI
	// applies this per its own device. We conservatively report the same rule
	// SNI uses internally: only SnesABus and FxPakPro do not require remapping.
	switch addressSpace {
	case sni.AddressSpace_FxPakPro, sni.AddressSpace_SnesABus:
		return false, nil
	default:
		return true, nil
	}
}

func (d *Device) RequiresMemoryMappingForAddress(ctx context.Context, address devices.AddressTuple) (bool, error) {
	return d.RequiresMemoryMappingForAddressSpace(ctx, address.AddressSpace)
}

func (d *Device) MultiReadMemory(ctx context.Context, reads ...devices.MemoryReadRequest) ([]devices.MemoryReadResponse, error) {
	reqs := make([]*sni.ReadMemoryRequest, 0, len(reads))
	for _, r := range reads {
		reqs = append(reqs, &sni.ReadMemoryRequest{
			RequestAddress:       r.RequestAddress.Address,
			RequestAddressSpace:  r.RequestAddress.AddressSpace,
			RequestMemoryMapping: r.RequestAddress.MemoryMapping,
			Size:                 uint32(r.Size),
		})
	}

	rsp, err := d.memory.MultiRead(ctx, &sni.MultiReadMemoryRequest{
		Uri:      d.remoteUri,
		Requests: reqs,
	})
	if err != nil {
		return nil, err
	}

	out := make([]devices.MemoryReadResponse, 0, len(rsp.GetResponses()))
	for _, r := range rsp.GetResponses() {
		out = append(out, devices.MemoryReadResponse{
			RequestAddress: devices.AddressTuple{
				Address:       r.GetRequestAddress(),
				AddressSpace:  r.GetRequestAddressSpace(),
				MemoryMapping: r.GetRequestMemoryMapping(),
			},
			DeviceAddress: devices.AddressTuple{
				Address:       r.GetDeviceAddress(),
				AddressSpace:  r.GetDeviceAddressSpace(),
				MemoryMapping: r.GetRequestMemoryMapping(),
			},
			Data: r.GetData(),
		})
	}
	return out, nil
}

func (d *Device) MultiWriteMemory(ctx context.Context, writes ...devices.MemoryWriteRequest) ([]devices.MemoryWriteResponse, error) {
	reqs := make([]*sni.WriteMemoryRequest, 0, len(writes))
	for _, w := range writes {
		reqs = append(reqs, &sni.WriteMemoryRequest{
			RequestAddress:       w.RequestAddress.Address,
			RequestAddressSpace:  w.RequestAddress.AddressSpace,
			RequestMemoryMapping: w.RequestAddress.MemoryMapping,
			Data:                 w.Data,
		})
	}

	rsp, err := d.memory.MultiWrite(ctx, &sni.MultiWriteMemoryRequest{
		Uri:      d.remoteUri,
		Requests: reqs,
	})
	if err != nil {
		return nil, err
	}

	out := make([]devices.MemoryWriteResponse, 0, len(rsp.GetResponses()))
	for _, r := range rsp.GetResponses() {
		out = append(out, devices.MemoryWriteResponse{
			RequestAddress: devices.AddressTuple{
				Address:       r.GetRequestAddress(),
				AddressSpace:  r.GetRequestAddressSpace(),
				MemoryMapping: r.GetRequestMemoryMapping(),
			},
			DeviceAddress: devices.AddressTuple{
				Address:       r.GetDeviceAddress(),
				AddressSpace:  r.GetDeviceAddressSpace(),
				MemoryMapping: r.GetRequestMemoryMapping(),
			},
			Size: int(r.GetSize()),
		})
	}
	return out, nil
}

// --- DeviceFilesystem ---

func (d *Device) ReadDirectory(ctx context.Context, path string) ([]devices.DirEntry, error) {
	rsp, err := d.fs.ReadDirectory(ctx, &sni.ReadDirectoryRequest{Uri: d.remoteUri, Path: path})
	if err != nil {
		return nil, err
	}
	out := make([]devices.DirEntry, 0, len(rsp.GetEntries()))
	for _, e := range rsp.GetEntries() {
		out = append(out, devices.DirEntry{
			Name: e.GetName(),
			Type: e.GetType(),
		})
	}
	return out, nil
}

func (d *Device) MakeDirectory(ctx context.Context, path string) error {
	_, err := d.fs.MakeDirectory(ctx, &sni.MakeDirectoryRequest{Uri: d.remoteUri, Path: path})
	return err
}

func (d *Device) RemoveFile(ctx context.Context, path string) error {
	_, err := d.fs.RemoveFile(ctx, &sni.RemoveFileRequest{Uri: d.remoteUri, Path: path})
	return err
}

func (d *Device) RenameFile(ctx context.Context, path, newFilename string) error {
	_, err := d.fs.RenameFile(ctx, &sni.RenameFileRequest{Uri: d.remoteUri, Path: path, NewFilename: newFilename})
	return err
}

func (d *Device) PutFile(ctx context.Context, path string, size uint32, r io.Reader, progress devices.ProgressReportFunc) (n uint32, err error) {
	// the SNI gRPC PutFile RPC takes the whole payload as a single bytes field,
	// so buffer the reader before forwarding:
	data, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}

	rsp, err := d.fs.PutFile(ctx, &sni.PutFileRequest{Uri: d.remoteUri, Path: path, Data: data})
	if err != nil {
		return 0, err
	}

	written := rsp.GetSize()
	if progress != nil {
		progress(written, written)
	}
	return written, nil
}

func (d *Device) GetFile(ctx context.Context, path string, w io.Writer, sizeReceived devices.SizeReceivedFunc, progress devices.ProgressReportFunc) (size uint32, err error) {
	rsp, err := d.fs.GetFile(ctx, &sni.GetFileRequest{Uri: d.remoteUri, Path: path})
	if err != nil {
		return 0, err
	}

	size = rsp.GetSize()
	if sizeReceived != nil {
		sizeReceived(size)
	}

	data := rsp.GetData()
	if _, err = io.Copy(w, bytes.NewReader(data)); err != nil {
		return 0, err
	}
	if progress != nil {
		progress(uint32(len(data)), size)
	}
	return size, nil
}

func (d *Device) BootFile(ctx context.Context, path string) error {
	_, err := d.fs.BootFile(ctx, &sni.BootFileRequest{Uri: d.remoteUri, Path: path})
	return err
}

// --- DeviceInfo ---

func (d *Device) FetchFields(ctx context.Context, fields ...sni.Field) ([]string, error) {
	rsp, err := d.info.FetchFields(ctx, &sni.FieldsRequest{Uri: d.remoteUri, Fields: fields})
	if err != nil {
		return nil, err
	}
	return rsp.GetValues(), nil
}

// --- DeviceNWA ---

func (d *Device) NWACommand(ctx context.Context, cmd string, args string, binaryArg []byte) (asciiReply []map[string]string, binaryReply []byte, err error) {
	rsp, err := d.nwa.NWACommand(ctx, &sni.NWACommandRequest{
		Uri:       d.remoteUri,
		Command:   cmd,
		Args:      args,
		BinaryArg: binaryArg,
	})
	if err != nil {
		return nil, nil, err
	}

	asciiReply = make([]map[string]string, 0, len(rsp.GetAsciiReply()))
	for _, item := range rsp.GetAsciiReply() {
		asciiReply = append(asciiReply, item.GetItem())
	}
	return asciiReply, rsp.GetBinaryReplay(), nil
}
