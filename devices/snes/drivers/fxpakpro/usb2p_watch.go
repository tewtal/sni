package fxpakpro

import (
	"context"
	"fmt"
	"sni/devices"
	"sni/devices/snes/mapping"
	"sni/protos/sni"
	"sni/protos/usb2p"

	"google.golang.org/grpc/codes"
)

// mappingTranslate resolves a SNI address tuple to a FxPakPro device address.
func mappingTranslate(a devices.AddressTuple) (uint32, error) {
	return mapping.TranslateAddress(a, sni.AddressSpace_FxPakPro)
}

// usb2pWatchSession is one client's registered watches plus its subscription to
// the pump's EVENT stream. Watch IDs are device-global, so a session removes
// only its own IDs on teardown (never WATCH_CLEAR). Created by startWatchSession,
// released with close().
type usb2pWatchSession struct {
	d        *Device
	pump     *usb2pPump
	watchIDs []uint16       // device-global IDs owned by this session, by spec index
	owned    map[uint16]int // watch_id -> spec index
	events   <-chan usb2pFrame
	unsub    func()
	closed   bool
}

// usb2pWatchSpec describes one watch to register.
type usb2pWatchSpec struct {
	Space      uint8
	Offset     uint64
	Length     uint16
	IntervalMs uint16
	Initial    bool
	Contexts   []usb2p.WatchContext
}

// startWatchSession sends WATCH_ADD for each spec and subscribes to the pump for
// the resulting events. On any error it removes whatever was already registered.
func (d *Device) startWatchSession(ctx context.Context, specs []usb2pWatchSpec) (*usb2pWatchSession, error) {
	if int(d.usb2pCaps.MaxWatches) > 0 && len(specs) > int(d.usb2pCaps.MaxWatches) {
		return nil, fmt.Errorf("usb2p watch: %d watches exceeds device max %d", len(specs), d.usb2pCaps.MaxWatches)
	}
	pump := d.pump()
	if pump == nil {
		return nil, fmt.Errorf("usb2p watch: pump not running")
	}

	s := &usb2pWatchSession{
		d:     d,
		pump:  pump,
		owned: make(map[uint16]int),
	}

	for i, spec := range specs {
		req, err := usb2p.WatchAddRequest(spec.Space, spec.Offset, spec.Length, spec.IntervalMs, spec.Initial, spec.Contexts, d.usb2pNextTxnID())
		if err != nil {
			s.removeAll(ctx)
			return nil, err
		}
		h, payloads, err := d.usb2pRequest(ctx, req, func(h usb2p.Header) bool {
			return h.Type == usb2p.TypeRSP
		})
		if err != nil {
			s.removeAll(ctx)
			return nil, err
		}
		if h.Status != usb2p.StatusOK || len(payloads) == 0 {
			s.removeAll(ctx)
			return nil, fmt.Errorf("usb2p watch_add[%d]: status %s", i, usb2p.StatusString(h.Status))
		}
		id, err := usb2p.ParseWatchID(payloads[len(payloads)-1])
		if err != nil {
			s.removeAll(ctx)
			return nil, err
		}
		wid := uint16(id)
		s.watchIDs = append(s.watchIDs, wid)
		s.owned[wid] = i
	}

	// Deliver this session's events plus global WATCH_DROPPED reports. The filter
	// reads only the watch_id (payload[0:2], u16 LE) so other sessions' events
	// stay out of this channel; the full parse happens once, in WatchMemory.
	s.events, s.unsub = pump.subscribe(func(h usb2p.Header, payload []byte) bool {
		if h.Type != usb2p.TypeEVENT {
			return false
		}
		if h.Status == usb2p.StatusWATCH_DROPPED {
			return true
		}
		if len(payload) < 2 {
			return false
		}
		_, mine := s.owned[uint16(payload[0])|uint16(payload[1])<<8]
		return mine
	})
	return s, nil
}

// close removes this session's watches and unsubscribes from the pump (the pump
// itself stays running for the device's lifetime).
func (s *usb2pWatchSession) close(ctx context.Context) {
	if s.closed {
		return
	}
	s.closed = true
	if s.unsub != nil {
		s.unsub()
	}
	s.removeAll(ctx)
}

// removeAll issues WATCH_REMOVE for each of this session's IDs. Best-effort: a
// failure to remove one does not stop removing the rest.
func (s *usb2pWatchSession) removeAll(ctx context.Context) {
	if s.d.pump() == nil {
		s.watchIDs = nil
		return
	}
	for _, wid := range s.watchIDs {
		req := usb2p.WatchRemoveRequest(uint32(wid), s.d.usb2pNextTxnID())
		_, _, _ = s.d.usb2pRequest(ctx, req, func(h usb2p.Header) bool {
			return h.Type == usb2p.TypeRSP
		})
	}
	s.watchIDs = nil
}

// translateWatchSpec converts a SNI-addressed watch request into a USB2P spec,
// translating the watch and context addresses to USB2P spaces (as reads do) and
// clamping the interval to the supported range.
func (d *Device) translateWatchSpec(req devices.MemoryWatchRequest) (usb2pWatchSpec, error) {
	if req.Size == 0 {
		return usb2pWatchSpec{}, fmt.Errorf("usb2p watch: size must be > 0")
	}
	if int(req.Size) > usb2p.MaxWatchLen {
		return usb2pWatchSpec{}, fmt.Errorf("usb2p watch: size %d exceeds max %d", req.Size, usb2p.MaxWatchLen)
	}
	fx, err := mappingTranslate(req.Address)
	if err != nil {
		return usb2pWatchSpec{}, err
	}
	space, offset := usb2pPakSpace(fx)

	interval := req.IntervalMs
	if interval == 0 {
		interval = usb2p.WatchDefaultInterval
	} else if interval < usb2p.WatchMinInterval {
		interval = usb2p.WatchMinInterval
	}

	spec := usb2pWatchSpec{
		Space:      space,
		Offset:     offset,
		Length:     req.Size,
		IntervalMs: interval,
		Initial:    req.Initial,
	}
	for _, c := range req.Contexts {
		cfx, err := mappingTranslate(c.Address)
		if err != nil {
			return usb2pWatchSpec{}, err
		}
		cspace, coffset := usb2pPakSpace(cfx)
		spec.Contexts = append(spec.Contexts, usb2p.WatchContext{
			Space:  cspace,
			Offset: coffset,
			Length: c.Size,
		})
	}
	return spec, nil
}

// WatchMemory implements devices.DeviceMemoryWatch: it registers the watches,
// blocks calling deliver per event until ctx is cancelled, then removes them.
// Returns codes.Unimplemented if the device is not in USB2P mode.
func (d *Device) WatchMemory(ctx context.Context, deliver func(devices.MemoryWatchEvent) error, watches ...devices.MemoryWatchRequest) error {
	if !d.usb2pMode {
		return devices.WithCode(codes.Unimplemented, fmt.Errorf("usb2p watch: device is not in USB2P mode"))
	}
	specs := make([]usb2pWatchSpec, len(watches))
	for i, r := range watches {
		s, err := d.translateWatchSpec(r)
		if err != nil {
			return err
		}
		specs[i] = s
	}

	sess, err := d.startWatchSession(ctx, specs)
	if err != nil {
		return err
	}
	defer sess.close(context.Background()) // remove watches even if ctx is done

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-sess.events:
			if !ok {
				return fmt.Errorf("usb2p watch: event stream closed")
			}
			ev, deliverable := sess.parseEvent(f)
			if !deliverable {
				continue // unparseable, or an event for another session's watch
			}
			if derr := deliver(ev); derr != nil {
				return derr
			}
		}
	}
}

// parseEvent decodes one EVENT frame into a MemoryWatchEvent. deliverable is
// false on a parse failure or an event for a watch_id this session does not own;
// WATCH_DROPPED reports are always delivered.
func (s *usb2pWatchSession) parseEvent(f usb2pFrame) (devices.MemoryWatchEvent, bool) {
	if f.h.Status == usb2p.StatusWATCH_DROPPED {
		d, err := usb2p.ParseWatchDropped(f.payload)
		if err != nil {
			return devices.MemoryWatchEvent{}, false
		}
		return devices.MemoryWatchEvent{Coalesced: d.CoalescedCount, Dropped: d.DroppedCount}, true
	}
	ev, err := usb2p.ParseWatchEvent(f.payload)
	if err != nil {
		return devices.MemoryWatchEvent{}, false
	}
	idx, mine := s.owned[ev.WatchID]
	if !mine {
		return devices.MemoryWatchEvent{}, false
	}
	contexts := make([][]byte, len(ev.Contexts))
	for i, c := range ev.Contexts {
		contexts[i] = append([]byte(nil), c.Data...)
	}
	return devices.MemoryWatchEvent{
		WatchIndex: idx,
		Tick:       uint64(ev.Tick),
		Sequence:   ev.EventSeq,
		Data:       append([]byte(nil), ev.Data...),
		Contexts:   contexts,
	}, true
}
