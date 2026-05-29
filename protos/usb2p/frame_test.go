package usb2p

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// Golden vectors generated from the authoritative Python reference
// (f:\Code\sd2snes-host\usb2p_frame.py). If the firmware schema changes,
// regenerate these rather than hand-editing.
func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

func TestSchemaVersionPinned(t *testing.T) {
	// Catch a firmware schema bump: this port targets schema v2.
	if SchemaVersion != 2 {
		t.Fatalf("SchemaVersion = %d, expected 2 (re-port consts.go if firmware schema changed)", SchemaVersion)
	}
	if HeaderLen != 0x18 || HeaderWireLen != 0x1A || Version != 3 {
		t.Fatalf("framing constants drifted: HeaderLen=%#x HeaderWireLen=%#x Version=%d", HeaderLen, HeaderWireLen, Version)
	}
}

func TestCRC16(t *testing.T) {
	// from usb2p_frame.crc16
	if got := CRC16(nil); got != 0xFFFF {
		t.Errorf("CRC16(empty) = %#04x, want 0xffff", got)
	}
	if got := CRC16([]byte("abc")); got != 0x5749 {
		t.Errorf("CRC16(\"abc\") = %#04x, want 0x5749", got)
	}
}

func TestEncodeGolden(t *testing.T) {
	cases := []struct {
		name string
		got  []byte
		want string
	}{
		{"hello", HeaderOnly(TypeREQ, OpHELLO, 1, 0), "5532503203180170000040000100000000000000000000008d44"},
		{"info_req", InfoRequest(2), "553250320318013400004000020000000000000000000000fa55"},
		{"reset", ResetRequest(0), "55325032031801300100400000000000000000000000000080c3"},
		{"watch_remove", WatchRemoveRequest(0x1234, 8), "55325032031801410000000008000000000004000000000094c334120000"},
		{"watch_clear", WatchClearRequest(9), "553250320318014200004000090000000000000000000000d9f4"},
		{"time_req", TimeGetRequest(10), "5532503203180135000040000a00000000000000000000004a1a"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hex.EncodeToString(c.got); got != c.want {
				t.Errorf("\n got %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestReadRequestGolden(t *testing.T) {
	got, err := ReadRequest(SpaceSNES, []Segment{{Offset: 0xF50000, Length: 0x400}}, 3)
	if err != nil {
		t.Fatal(err)
	}
	want := "55325032031801010100000003000000000014000000000083cc010000000000f500000000000004000000000000"
	if h := hex.EncodeToString(got); h != want {
		t.Errorf("read_snes:\n got %s\nwant %s", h, want)
	}

	got, err = ReadRequest(SpaceSNES, []Segment{{0xF50000, 16}, {0xE00000, 32}}, 4)
	if err != nil {
		t.Fatal(err)
	}
	want = "55325032031801010100000004000000000024000000000073f7020000000000f5000000000010000000000000000000e000000000002000000000000000"
	if h := hex.EncodeToString(got); h != want {
		t.Errorf("read_scatter:\n got %s\nwant %s", h, want)
	}
}

func TestWriteFramesGolden(t *testing.T) {
	req, err := WriteRequest(SpaceSNES, []Segment{{Offset: 0x1000, Length: 8}}, 5)
	if err != nil {
		t.Fatal(err)
	}
	wantReq := "5532503203180102010000000500000000001400000000007b340100000000100000000000000800000000000000"
	if h := hex.EncodeToString(req); h != wantReq {
		t.Errorf("write_req:\n got %s\nwant %s", h, wantReq)
	}

	dat := DATFrame(OpWRITE, SpaceSNES, 5, 1, []byte{0, 1, 2, 3, 4, 5, 6, 7}, true)
	wantDat := "55325032031803020100100005000000010008000000000008cc0001020304050607"
	if h := hex.EncodeToString(dat); h != wantDat {
		t.Errorf("write_dat:\n got %s\nwant %s", h, wantDat)
	}
}

func TestWatchAddGolden(t *testing.T) {
	got, err := WatchAddRequest(SpaceSNES, 0xF50000, 4, 4, false, nil, 7)
	if err != nil {
		t.Fatal(err)
	}
	want := "55325032031801400100000007000000000010000000000013c30000f500000000000400040000000000"
	if h := hex.EncodeToString(got); h != want {
		t.Errorf("watch_add:\n got %s\nwant %s", h, want)
	}
}

func TestRWDescriptorGolden(t *testing.T) {
	got, err := BuildRWDescriptor([]Segment{{Offset: 0xF50000, Length: 0x400}})
	if err != nil {
		t.Fatal(err)
	}
	want := "010000000000f500000000000004000000000000"
	if h := hex.EncodeToString(got); h != want {
		t.Errorf("rwdesc:\n got %s\nwant %s", h, want)
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	payload := []byte("hello payload data")
	frame := Encode(Header{Type: TypeRSP, Opcode: OpREAD, Space: SpaceSNES, Status: StatusOK, TxnID: 0xDEADBEEF, Seq: 7}, payload)
	h, gotPayload, n, err := Decode(frame)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(frame) {
		t.Errorf("consumed %d, want %d", n, len(frame))
	}
	if h.Type != TypeRSP || h.Opcode != OpREAD || h.Space != SpaceSNES || h.TxnID != 0xDEADBEEF || h.Seq != 7 {
		t.Errorf("header mismatch: %+v", h)
	}
	if int(h.Length) != len(payload) || !bytes.Equal(gotPayload, payload) {
		t.Errorf("payload mismatch: %q", gotPayload)
	}
}

func TestDecodeErrors(t *testing.T) {
	good := HeaderOnly(TypeREQ, OpHELLO, 1, 0)

	if _, _, _, err := Decode(good[:10]); err != ErrTruncatedHeader {
		t.Errorf("short header: got %v, want ErrTruncatedHeader", err)
	}

	badMagic := append([]byte(nil), good...)
	badMagic[0] = 'X'
	if _, _, _, err := Decode(badMagic); err == nil {
		t.Error("bad magic: expected error")
	}

	badCRC := append([]byte(nil), good...)
	badCRC[HeaderLen] ^= 0x01
	if _, _, _, err := Decode(badCRC); err == nil {
		t.Error("bad crc: expected error")
	}
}

func TestWithTxnID(t *testing.T) {
	orig := Encode(Header{Type: TypeREQ, Opcode: OpREAD, Space: SpaceSNES, TxnID: 0x11111111}, []byte{1, 2, 3})
	rewritten := WithTxnID(orig, 0x22222222)

	// Decoding must succeed (CRC recomputed) and reflect the new txn id.
	h, payload, _, err := Decode(rewritten)
	if err != nil {
		t.Fatalf("decode rewritten: %v", err)
	}
	if h.TxnID != 0x22222222 {
		t.Errorf("txn id = %#x, want 0x22222222", h.TxnID)
	}
	if h.Opcode != OpREAD || h.Space != SpaceSNES || !bytes.Equal(payload, []byte{1, 2, 3}) {
		t.Errorf("rewritten frame altered other fields: %+v %v", h, payload)
	}
	// Original must be unchanged (WithTxnID copies).
	ho, _, _, _ := Decode(orig)
	if ho.TxnID != 0x11111111 {
		t.Errorf("original mutated: txn = %#x", ho.TxnID)
	}
}

func TestParseInfo(t *testing.T) {
	// Lay out the payload exactly as the firmware INFO builder does
	// (sd2snes src/usb2p.c): 16-byte prefix then the three strings at their
	// fixed offsets.
	payload := make([]byte, InfoPayloadLen)
	payload[InfoFwVerOffset] = 0x21 // fwver low byte
	payload[InfoFeaturesOffset] = 0x03
	payload[InfoCfgFlagsOffset] = 0x01
	copy(payload[InfoCurrentRomOffset:], "/games/zelda.sfc\x00")
	copy(payload[InfoVersionOffset:], "1.11.0\x00")
	copy(payload[InfoDeviceNameOffset:], "FXPAKPRO\x00")
	in, err := ParseInfo(payload)
	if err != nil {
		t.Fatal(err)
	}
	if in.CurrentROM != "/games/zelda.sfc" || in.Version != "1.11.0" || in.DeviceName != "FXPAKPRO" {
		t.Errorf("ParseInfo strings = %+v", in)
	}
	if in.FirmwareVersion != 0x21 || in.Features != 0x03 || in.CfgFlags != 0x01 {
		t.Errorf("ParseInfo prefix = fwver=%#x features=%#x cfg=%#x", in.FirmwareVersion, in.Features, in.CfgFlags)
	}
}

func TestParseHelloRoundTrip(t *testing.T) {
	// Build a HELLO RSP payload and parse it back.
	p := make([]byte, HelloPayloadLen)
	le := func(off int, v uint16) { p[off] = byte(v); p[off+1] = byte(v >> 8) }
	le(HelloMinVersionOffset, 1)
	le(HelloMaxVersionOffset, 3)
	p[HelloCapabilitiesOffset] = CapHeaderCRC | CapACKNAKResync | CapMaxOutstanding1
	le(HelloMaxRXMessagePayloadOffset, 0x400)
	le(HelloMaxTXDATPayloadOffset, 0x400)
	p[HelloMaxOutstandingTxnsOffset] = 1
	p[HelloMaxOpenFilesOffset] = 1
	p[HelloMaxWatchesOffset] = 8
	p[HelloMaxSegmentsOffset] = 8

	h, err := ParseHello(p)
	if err != nil {
		t.Fatal(err)
	}
	if h.MinVersion != 1 || h.MaxVersion != 3 || h.MaxWatches != 8 || h.MaxSegments != 8 || h.MaxTXDATPayload != 0x400 {
		t.Errorf("ParseHello = %+v", h)
	}
	if !h.SupportsVersion() {
		t.Error("SupportsVersion = false, want true (version 3 in [1,3])")
	}
}
