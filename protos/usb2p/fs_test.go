package usb2p

import (
	"encoding/hex"
	"testing"
)

// FS golden vectors from usb2p_frame.py.
func TestFSGolden(t *testing.T) {
	mk := func(b []byte, err error) []byte {
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	cases := []struct {
		name string
		got  []byte
		want string
	}{
		{"fopen", mk(FOpenRequest("/foo.bin", FModeRead, 0, 11)), "5532503203180110000000000b00000000000c0000000000fc0e010000002f666f6f2e62696e"},
		{"fread", FReadRequest(7, 0, 256, 12), "5532503203180111000000000c00000000001800000000005b41070000000000000000000000000000000001000000000000"},
		{"fwrite", mk(FWriteRequest(7, 0, []byte{1, 2, 3, 4}, 13)), "5532503203180112000000000d00000000001c000000000057f607000000000000000000000000000000040000000000000001020304"},
		{"fclose", FCloseRequest(7, 14), "5532503203180115000000000e0000000000040000000000e21b07000000"},
		{"opendir", mk(OpenDirRequest("/menu", 15)), "5532503203180119000000000f0000000000050000000000db0a2f6d656e75"},
		{"readdir", ReadDirRequest(3, 1024, 16), "553250320318011a00000000100000000000080000000000ff0c0300000000040000"},
		{"closedir", CloseDirRequest(3, 17), "553250320318011f00000000110000000000040000000000115203000000"},
		{"mkdir", mk(MkdirRequest("/new", 18)), "553250320318011b0000000012000000000004000000000057972f6e6577"},
		{"unlink", mk(UnlinkRequest("/old", 19)), "553250320318011c0000000013000000000004000000000018652f6f6c64"},
		{"rename", mk(RenameRequest("/a", "/b", 20)), "553250320318011d00000000140000000000080000000000bcf2020002002f612f62"},
		{"stat", mk(StatRequest("/foo.bin", 21)), "55325032031801160000000015000000000008000000000036032f666f6f2e62696e"},
		{"statfs", mk(StatfsRequest("", 22)), "553250320318011e00004000160000000000000000000000f50d"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hex.EncodeToString(c.got); got != c.want {
				t.Errorf("\n got %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestParseFOpen(t *testing.T) {
	p := make([]byte, FopenRspLen)
	le := func(off int, v uint32) {
		p[off] = byte(v)
		p[off+1] = byte(v >> 8)
		p[off+2] = byte(v >> 16)
		p[off+3] = byte(v >> 24)
	}
	le(0, 7)        // handle
	p[4] = 100      // size low byte = 100
	le(12, 0x1234)  // mtime
	p[16] = AttrARC // attr
	fi, err := ParseFOpen(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Handle != 7 || fi.Size != 100 || fi.MtimeFAT != 0x1234 || fi.Attr != AttrARC {
		t.Errorf("ParseFOpen = %+v", fi)
	}
}

func TestParseDirBatch(t *testing.T) {
	// Two entries: a file "a.sfc" (size 5) and a dir "sub".
	entry := func(typ, attr uint8, size uint64, name string) []byte {
		b := make([]byte, ReaddirEntryHdrLen+len(name))
		b[0] = typ
		b[1] = attr
		for i := 0; i < 8; i++ {
			b[4+i] = byte(size >> (8 * i))
		}
		b[16] = byte(len(name))
		b[17] = byte(len(name) >> 8)
		copy(b[ReaddirEntryHdrLen:], name)
		return b
	}
	batch := append(entry(0, AttrARC, 5, "a.sfc"), entry(1, AttrDIR, 0, "sub")...)
	entries, err := ParseDirBatch(batch)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries", len(entries))
	}
	if string(entries[0].Name) != "a.sfc" || entries[0].IsDir() {
		t.Errorf("entry0 = %+v", entries[0])
	}
	if string(entries[1].Name) != "sub" || !entries[1].IsDir() {
		t.Errorf("entry1 = %+v", entries[1])
	}
}

func TestValidatePath(t *testing.T) {
	if _, err := StatRequest("", 1); err == nil {
		t.Error("empty path should error for STAT")
	}
	if _, err := StatRequest("bad\\path", 1); err == nil {
		t.Error("backslash path should error")
	}
	if _, err := StatfsRequest("", 1); err != nil {
		t.Errorf("empty path allowed for STATFS: %v", err)
	}
}
