# USB2P-over-CDC support in SNI — design plan

Status: proposal (2026-05-27). Author: design draft for review before implementation.

## 1. Goal

Add full **USB2P** protocol support to SNI for the FX Pak Pro / sd2snes, where USB2P
rides over the **existing CDC serial path** (the same `go.bug.st/serial` port the
`fxpakpro` driver already opens) as a runtime **protocol upgrade** — *not* over the
vendor endpoint (iface 2 / EP4). No cgo, no WinUSB/libusb dependency.

Features to support: memory read/write, control + info, filesystem, and **pushed
memory watches** (a new SNI streaming extension).

References (read-only, outside this repo):
- `f:\Code\libusb2p` — the C library and `include/usb2p_protocol_generated.h` (the
  constants source of truth, schema v2).
- `f:\Code\sd2snes-host\cdc2p_host.py` — the authoritative **CDC** host: shows the
  upgrade handshake and frame read loop.
- `f:\Code\sd2snes-host\usb2p_frame.py` — the reference frame encode/decode + every
  request/response payload builder/parser. Our Go codec mirrors this byte-for-byte.

## 2. Protocol facts (schema v2 — supersedes older notes)

From `usb2p_protocol_generated.h`. **These differ from earlier (shelved) notes** —
trust these:

- Magic = `"U2P2"` (`U`,`2`,`P`,`2`). VERSION = 3, SCHEMA_VERSION = 2.
- Header = **0x18 (24) bytes**, then **2-byte CRC** → wire len **0x1A (26)**.
  Layout (LE): magic[4], version(1)@4, header_len(1)@5, type(1)@6, opcode(1)@7,
  space(1)@8, status(1)@9, flags(u16)@0xA, txn_id(u32)@0xC, seq(u16)@0x10,
  length(u16)@0x12, reserved(u32)@0x14. CRC16 over the 24 header bytes, LE, @0x18.
- CRC = reflected CRC-16/IBM (MODBUS): init 0xFFFF, poly 0xA001, `crc ^= byte` then
  8× right-shift. (Verify against `usb2p_frame.py::crc16` and `usb2p_codec.c`.)
- Message types: REQ=1, RSP=2, DAT=3, ACK=4, NAK=5, EVENT=6, RESYNC=7, CANCEL=8.
- Flags: LAST=0x10, INITIAL=0x20, HDR_ONLY=0x40.
- Spaces: FILE=0, SNES=1, MSU=2, CMD=3, CONFIG=4, CFG=5.
- Caps/limits: MAX_RX_PAYLOAD=MAX_TX_DAT_PAYLOAD=0x400, MAX_SEGMENTS=8,
  MAX_WATCHES=8, MAX_WATCH_LEN=0x40, MAX_WATCH_CONTEXTS=4, default watch interval
  4ms (min 1ms). **max_outstanding = 1** (one data-bearing txn on the wire at a time).
- Status codes: OK=0, plus the E* set (ENOENT=3, EACCES=4, EBUSY=5, …, EUNSUPPORTED=0xD,
  WATCH_DROPPED=0xF, EIO=0x10, EBADF=0x11). Map to SNI/gRPC errors.
- HELLO negotiation: REQ HDR_ONLY → RSP with 0x18-byte payload carrying min/max
  version, capabilities(u32), max_rx_message_payload, max_tx_dat_payload,
  max_outstanding_txns, max_open_files, max_watches, max_watch_bytes_per_tick,
  max_event_bytes_per_tick, max_event_burst, max_segments. **Honor these caps** at
  runtime (don't hardcode the header constants — the device's HELLO wins).

### Transaction shapes (mirror usb2p_frame.py)
- **READ**: REQ(opcode READ, space, payload = rw_descriptor) → RSP(payload = u64 total
  length) → DAT chunks (seq 1..N, last carries LAST) totaling that length. rw_descriptor
  = segment_count(u16), reserved(u16=0), then per segment {offset(u64), length(u64)}.
- **WRITE**: REQ(opcode WRITE, payload = rw_descriptor) → host sends DAT chunks
  (seq 1..N, LAST on last; zero-length write = REQ only) → RSP(payload = u64 written).
- **Header-only ops** (RESET/MENU_RESET/BOOT/POWER_CYCLE/INFO/TIME/HELLO): REQ HDR_ONLY
  → single RSP (some carry payload, e.g. INFO 0x180 bytes, TIME u64 BCD).
- **Filesystem**: FOPEN/FREAD/FWRITE/FTRUNCATE/FSYNC/FCLOSE/STAT/STATFS/SETATTR/
  SETTIMES/OPENDIR/READDIR/CLOSEDIR/MKDIR/UNLINK/RENAME — each REQ(payload)→RSP(payload),
  with FREAD streaming DAT back and READDIR returning batched entries (see §10.2 layout
  in usb2p_frame.parse_readdir_batch). MAX_OPEN_FILES=1, MAX_OPEN_DIRS=1.
- **Watches**: WATCH_ADD REQ(payload offset/length/interval/contexts) → RSP(u32 watch_id);
  WATCH_REMOVE REQ(u32 watch_id)→RSP; WATCH_CLEAR REQ HDR_ONLY→RSP. EVENT frames
  (type=EVENT, txn_id=0, device-global watch_id in payload) arrive unsolicited, interleaved
  with responses. WATCH_DROPPED carried as EVENT with status=WATCH_DROPPED.

### Watch ID ownership — critical
Watch IDs are **device-global**. On a client/stream teardown, WATCH_REMOVE only that
client's own IDs. **Never WATCH_CLEAR** to clean up one client — it nukes all clients'
watches.

## 3. The CDC upgrade handshake (from cdc2p_host.py)

Legacy fxpakpro firmware speaks the 512-byte `USBA` command protocol over CDC. The
USB2P/CDCv2 firmware accepts a one-shot **upgrade** command that flips the CDC byte
stream into USB2P framing for the rest of the session:

1. Open the CDC serial port. Toggle DTR off → sleep 50ms → flush input → DTR on. This
   is a session boundary (matches the existing `fxpakpro` open/DTR behavior).
2. Send a legacy 512-byte `USBA` command: magic `"USBA"`@0, opcode `OP_CDC2P = 16`@4,
   flags@6, size/offset big-endian @[252:256]/[256:260] (zero here). Same frame shape
   as SNI's existing `fxpakpro/info.go`.
3. Read the 512-byte legacy `USBA` response: magic `"USBA"`, byte[4] == `OP_RESPONSE = 15`,
   byte[5] == 0 (nonzero = upgrade failed → fall back to legacy, no USB2P).
4. From here the **same CDC byte stream** carries length-delimited USB2P frames.

PIDs (VID 0x1209): legacy `0x5A22`, USB2P/CDCv2 firmware `0x5A23`. Detection should
accept both; whether USB2P is available is determined by the upgrade ACK + HELLO, not
the PID alone.

Desync recovery: on a timeout/framing error mid-stream, send RESYNC and drain stale
frames, then re-HELLO (libusb2p README "Recovering a desynced stream").

## 4. SNI structure — "shared transport, layered protocol"

Chosen approach: factor the CDC open + serial byte I/O into a shared transport; the
legacy USBA codec and the new USB2P codec are two protocols layered over it. Extend the
`fxpakpro` driver in place (same `fxpakpro://` URI) rather than adding a second driver,
so two drivers never fight over one COM port. Negotiation at Init decides which protocol
a given connection uses; the rest of SNI is unaware of which won.

### Packages / files
```
protos/usb2p/                      (NEW, standalone, cgo-free, no SNI deps)
  doc.go
  consts.go            ports usb2p_protocol_generated.h (types, opcodes, spaces,
                       status, flags, header offsets, HELLO offsets, limits).
  crc.go               reflected CRC16/MODBUS (table or bitwise).
  frame.go             Header struct; Encode(Header,payload) / Decode(buf) → Header,payload.
  hello.go             HelloInfo struct + ParseHello(payload).
  rwdesc.go            BuildRWDescriptor(segments).
  payloads.go          request builders + response parsers mirroring usb2p_frame.py
                       (fopen/fread/.../stat/statfs/readdir/watch_add/parse_watch_event/…).
  *_test.go            golden-vector tests cross-checked against usb2p_frame.py output.

devices/snes/drivers/fxpakpro/
  transport.go         (NEW) extract CDC open/DTR/baud + readExact/writeExact/sendSerial
                       from driver.go::openPort and serial.go into a small transport type
                       both protocols share. Legacy path keeps current behavior.
  usb2p_upgrade.go     (NEW) the OP_CDC2P handshake; returns ok/err.
  usb2p_session.go     (NEW) the mux/dispatch loop: owns the port post-upgrade, a
                       txn_id→pending remap table, serializes (max_outstanding=1),
                       routes EVENT(txn_id=0) frames to registered watch subscribers,
                       handles RESYNC recovery. One reader goroutine ("the pump").
  usb2p_memory.go      (NEW) READ/WRITE via the session, with host-side chunking +
                       (optional) round-robin fairness across competing reads.
  usb2p_control.go     (NEW) RESET/MENU_RESET/BOOT/POWER_CYCLE/INFO/TIME.
  usb2p_fs.go          (NEW) filesystem ops via the session.
  usb2p_watch.go       (NEW) WATCH_ADD/REMOVE bookkeeping per subscriber.
  device.go            (MOD) Init: open transport → attempt upgrade+HELLO; on success
                       set mode=USB2P and start the pump, else mode=Legacy. Dispatch
                       each Device method to the legacy or usb2p implementation by mode.
```

The `fxpakpro.Device` stays one object per port behind its single mutex. In USB2P mode
the mutex still serializes request submission, but the pump goroutine owns reads so
unsolicited EVENTs surface even while idle.

## 5. Mapping USB2P → SNI interfaces

| SNI interface (devices/interfaces.go) | USB2P |
|---|---|
| `DeviceMemory.MultiReadMemory` | READ with one segment per request (or scatter up to `max_segments`). Address space mapping: SNI `FxPakPro` space → USB2P SNES/space mapping per existing memory.go conventions. |
| `DeviceMemory.MultiWriteMemory` | WRITE REQ + DAT stream chunked to `max_tx_dat_payload`. |
| `DeviceControl.ResetSystem` / `ResetToMenu` | RESET / MENU_RESET. (BOOT used by BootFile.) |
| `DeviceInfo.FetchFields` | INFO (parse the 0x180-byte payload: version/device/rom). |
| `DeviceFilesystem.*` | the FS opcode set. ReadDirectory→OPENDIR/READDIR/CLOSEDIR; PutFile→FOPEN(create)/FWRITE.../FCLOSE; GetFile→FOPEN(read)/FREAD...; MakeDirectory→MKDIR; RemoveFile→UNLINK; RenameFile→RENAME; BootFile→BOOT. |
| **new** memory watches | WATCH_ADD/REMOVE + EVENT push (see §6). |

USB2P exposes more FS than the legacy `DeviceFilesystem` interface (stat, statfs,
ftruncate, setattr, settimes). Those become the **FilesystemV2** extension (§6.2),
additive — legacy `DeviceFilesystem` stays.

## 6. New SNI extensions (proto + grpc)

The proto on `main` has **no** memory-watch service and **no** FilesystemV2. Both are
net-new. `protos/sni/sni.proto` must be edited and regenerated (protoc) — note
`sni.pb.go`/`sni_grpc.pb.go` are checked in.

### 6.1 Memory watch (push) — the headline extension
New streaming RPC on a new service, e.g.:
```proto
service DeviceMemoryWatch {
  // Server-streaming: client requests a set of watches; server pushes events until
  // the stream is cancelled, then removes exactly those watch IDs.
  rpc WatchMemory(WatchMemoryRequest) returns (stream MemoryWatchEvent) {}
}
message WatchMemoryRequest {
  string uri = 1;
  repeated WatchSpec watches = 2;   // address+size+interval(+optional context reads)
}
message WatchSpec { AddressTuple address = 1; uint32 size = 2; uint32 interval_ms = 3;
                    repeated AddressTuple contexts = 4; }
message MemoryWatchEvent {
  uint32 watch_index = 1;   // index into the request's watches
  uint64 tick = 2; uint32 sequence = 3;
  bytes data = 4;
  repeated bytes context_data = 5;
  uint32 dropped_events = 6; uint32 coalesced_events = 7;  // from WATCH_DROPPED
}
```
Server side (`services/grpcimpl/`): on stream start, resolve the device, ensure it's a
USB2P-mode fxpakpro, register the watches via the session (WATCH_ADD), keep a
map[deviceWatchID]→watchIndex, subscribe to the session's EVENT fan-out, translate each
EVENT to `MemoryWatchEvent`, send. On stream end/cancel: WATCH_REMOVE each owned ID
(never WATCH_CLEAR). Honor `max_watches` from HELLO; reject excess with EUNSUPPORTED.

Capability: add `DeviceCapability_WatchMemory` and advertise it only when the device
negotiated USB2P.

### 6.2 FilesystemV2 (optional this pass)
A `DeviceFilesystemV2` service exposing stat/statfs/ftruncate/setattr/settimes plus the
existing ops with richer entry metadata (size, mtime, attr from READDIR). Additive.
Can be deferred to a later stage without blocking the rest.

### 6.3 Raw USB2P frame passthrough (future — reserve for, don't build now)
A future extension where a client opens a **raw USB2P stream** (via gRPC bidi-stream
and/or the WS server) and submits lower-level frames directly to the device, with SNI
acting purely as the multiplexer. The client owns frame construction; SNI owns the wire,
the txn_id namespace, fairness, and EVENT routing.

We are **not building this now**, but it constrains the §7 session design so we don't
paint ourselves into a corner:
- The session's *foundational* contract must be **frame-level**, not RPC-shaped:
  `Submit(frame) → (responses, completion)` keyed by a SNI-allocated txn_id, plus
  `Subscribe() → <-chan EVENT`. The typed memory/fs/control/watch helpers (§5–6.1) are
  built *on top of* this primitive — they are not the only way in.
- **txn_id remapping is mandatory, not optional.** A raw client cannot be trusted to pick
  device-global txn_ids that don't collide with SNI's typed ops or other raw clients. So
  the session must rewrite each client's frame txn_id to a session-allocated id on the way
  out and reverse it on the way back. Build this remap table from day one even though a
  single internal caller wouldn't strictly need it — retrofitting it later is invasive.
- **EVENT fan-out is shared.** Raw clients and watch subscribers both consume the same
  EVENT stream; the fan-out must support N independent subscribers with per-subscriber
  filtering (a raw client may want all EVENTs; a watch client only its own watch IDs).
- **Frame validation / safety gate.** A raw client could send WATCH_CLEAR (nukes other
  clients' watches), RESYNC (desyncs the shared stream), CANCEL of someone else's txn, or
  a malformed/oversized frame. The passthrough path needs a policy layer (reject/transform
  these) — reserve a hook point in the session for it now, implement when raw is built.

Net effect on this plan: §7 specifies a frame-level session core with a txn_id remap
table and a multi-subscriber EVENT fan-out from the start. That is the only change the
raw-passthrough goal forces today.

## 7. The mux/session — concurrency design

**Foundational contract is frame-level** (so §6.3 raw passthrough and the typed helpers
are both just clients of it):
```
type Session interface {
    // Submit one logical request: a REQ frame plus any DAT frames, under a
    // SNI-allocated txn_id (the caller's txn_id in the frames is rewritten).
    // Returns the response frames as they complete.
    Submit(ctx, frames []Frame, completeWhen Predicate) ([]Frame, error)
    // Multi-subscriber EVENT fan-out; filter decides which EVENTs this subscriber sees.
    Subscribe(filter func(Frame) bool) (<-chan Frame, func() /*unsubscribe*/)
}
```
A **txn_id remap table** (client/internal txn_id ↔ session-allocated txn_id) is part of
the core from day one — required for raw clients, cheap for internal callers. The typed
memory/fs/control/watch helpers (§5–6.1) build their frames and call `Submit`/`Subscribe`.

One **pump** goroutine per USB2P device runs `Decode`-on-the-wire in a loop:
- REQ/RSP/DAT/NAK with `txn_id != 0` → look up the pending transaction, feed it; on
  LAST DAT (or terminal RSP/NAK) complete it and let the next queued submission go
  (device is max_outstanding=1, so submissions are serialized through a single in-flight
  slot guarded by the Device mutex / a channel).
- EVENT (`txn_id == 0`) → fan out to **all subscribers** through their per-subscriber
  filter (copy payload out; it's only valid for the call). Watch clients filter to their
  own watch IDs; a future raw client may take all. WATCH_DROPPED EVENT → dropped/coalesced.
- timeout/framing error → mark in-flight failed, RESYNC + drain + re-HELLO, fail or retry.

Fairness across competing bulk reads is host-side (segmented round-robin, 32–64KB
segments) per the libusb2p README; first pass can be run-to-completion (FIFO) and add
fairness later — call this out as a known follow-up, not a blocker.

## 8. Staging (each stage independently shippable)

1. **Codec + transport + upgrade + HELLO.** `protos/usb2p` package with golden-vector
   tests vs. `usb2p_frame.py`; extract the shared CDC transport; implement OP_CDC2P
   upgrade and HELLO; prove with an INFO round-trip. **No behavior change to legacy.**
2. **Memory R/W + control/info** over USB2P when negotiated; legacy fallback intact.
3. **Filesystem** (legacy `DeviceFilesystem` mapping; FilesystemV2 optional).
4. **Watch push**: the pump's EVENT fan-out + the new `DeviceMemoryWatch` RPC.

## 9. Risks / open questions

- **No idle pump today.** SNI's fxpakpro Device is strict request/response under one
  mutex. Watch push requires a continuous reader owning the port; standing it up is the
  largest single change and the reason watches are staged last.
- **Address-space mapping.** Confirm how SNI's `AddressSpace_FxPakPro`/`SnesABus` map to
  USB2P spaces (SNES vs FILE vs CFG) — reuse the existing `fxpakpro/memory.go` mapping.
- **protoc regen.** Need the same protoc/plugin versions used to generate the checked-in
  `*.pb.go`. Confirm toolchain before editing the proto.
- **Upgrade detection cost.** Probing OP_CDC2P on every fxpakpro open adds a round-trip;
  consider gating on PID 0x5A23 or a config flag, with graceful legacy fallback on NAK.
- **Schema drift.** `usb2p_protocol_generated.h` is generated from the firmware schema;
  pin the schema version we port and assert `SCHEMA_VERSION == 2` in a test so a firmware
  bump is caught.
```
