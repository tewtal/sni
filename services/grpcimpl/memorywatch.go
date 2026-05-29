package grpcimpl

import (
	"net/url"
	"sni/devices"
	"sni/protos/sni"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type DeviceMemoryWatchService struct {
	sni.UnimplementedDeviceMemoryWatchServer
}

func (s *DeviceMemoryWatchService) WatchMemory(
	request *sni.WatchMemoryRequest,
	stream sni.DeviceMemoryWatch_WatchMemoryServer,
) error {
	uri, err := url.Parse(request.GetUri())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if len(request.GetWatches()) == 0 {
		return status.Error(codes.InvalidArgument, "at least one watch is required")
	}

	driver, device, err := devices.DeviceByUri(uri)
	if err != nil {
		return grpcError(err)
	}
	if _, err := driver.HasCapabilities(sni.DeviceCapability_WatchMemory); err != nil {
		return status.Error(codes.Unimplemented, err.Error())
	}

	watches := make([]devices.MemoryWatchRequest, len(request.GetWatches()))
	for i, w := range request.GetWatches() {
		watches[i] = devices.MemoryWatchRequest{
			Address: devices.AddressTuple{
				Address:       w.GetRequestAddress(),
				AddressSpace:  w.GetRequestAddressSpace(),
				MemoryMapping: w.GetRequestMemoryMapping(),
			},
			Size:       uint16(w.GetSize()),
			IntervalMs: uint16(w.GetIntervalMilliseconds()),
			Initial:    w.GetInitial(),
		}
		for _, c := range w.GetContexts() {
			watches[i].Contexts = append(watches[i].Contexts, devices.MemoryWatchContext{
				Address: devices.AddressTuple{
					Address:       c.GetRequestAddress(),
					AddressSpace:  c.GetRequestAddressSpace(),
					MemoryMapping: c.GetRequestMemoryMapping(),
				},
				Size: uint16(c.GetSize()),
			})
		}
	}

	// WatchMemory blocks until the stream context is cancelled (client
	// disconnect), which triggers watch removal device-side.
	deliver := func(ev devices.MemoryWatchEvent) error {
		return stream.Send(&sni.MemoryWatchEvent{
			WatchIndex:      uint32(ev.WatchIndex),
			Tick:            ev.Tick,
			Sequence:        ev.Sequence,
			Data:            ev.Data,
			ContextData:     ev.Contexts,
			CoalescedEvents: ev.Coalesced,
			DroppedEvents:   ev.Dropped,
		})
	}

	err = device.WatchMemory(stream.Context(), deliver, watches...)
	if err != nil {
		return grpcError(err)
	}
	return nil
}
