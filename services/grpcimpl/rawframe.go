package grpcimpl

import (
	"io"
	"net/url"
	"sni/devices"
	"sni/protos/sni"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type DeviceRawFrameService struct {
	sni.UnimplementedDeviceRawFrameServer
}

// rawFrameSink adapts the device-side RawFrameSink onto the gRPC stream.
type rawFrameSink struct {
	stream sni.DeviceRawFrame_OpenStreamServer
}

func (s rawFrameSink) Frame(frame []byte) error {
	return s.stream.Send(&sni.RawFrameFromDevice{
		Message: &sni.RawFrameFromDevice_Frame{Frame: frame},
	})
}

func (s rawFrameSink) Error(message string) error {
	return s.stream.Send(&sni.RawFrameFromDevice{
		Message: &sni.RawFrameFromDevice_Error{Error: &sni.RawFrameError{Message: message}},
	})
}

func (s *DeviceRawFrameService) OpenStream(stream sni.DeviceRawFrame_OpenStreamServer) error {
	// First message must be Open with the device uri.
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	open := first.GetOpen()
	if open == nil {
		return status.Error(codes.InvalidArgument, "first message must be Open")
	}
	uri, err := url.Parse(open.GetUri())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	driver, device, err := devices.DeviceByUri(uri)
	if err != nil {
		return grpcError(err)
	}
	if _, err := driver.HasCapabilities(sni.DeviceCapability_RawFrame); err != nil {
		return status.Error(codes.Unimplemented, err.Error())
	}

	// Feed inbound client frames to the device. A receive error (half-close or
	// cancellation) closes incoming, unblocking the device-side session.
	incoming := make(chan []byte, 64)
	go func() {
		defer close(incoming)
		for {
			msg, rerr := stream.Recv()
			if rerr != nil {
				return // io.EOF on client half-close, or cancellation
			}
			if frame := msg.GetFrame(); frame != nil {
				select {
				case incoming <- frame:
				case <-stream.Context().Done():
					return
				}
			}
			// An Open after the first message is ignored.
		}
	}()

	onOpen := func(protocol string, limits map[string]uint32) error {
		return stream.Send(&sni.RawFrameFromDevice{
			Message: &sni.RawFrameFromDevice_Opened{
				Opened: &sni.RawFrameOpened{Protocol: protocol, Limits: limits},
			},
		})
	}

	err = device.RawFrame(stream.Context(), onOpen, incoming, rawFrameSink{stream: stream})
	if err != nil && err != io.EOF {
		return grpcError(err)
	}
	return nil
}
