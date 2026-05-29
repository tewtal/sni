package fxpakpro

import (
	"context"
	"fmt"
	"io"
	"sni/devices"
	"sni/protos/sni"
	"sni/protos/usb2p"
)

// usb2pTxnRequest sends a request frame and returns the RSP header and its
// payload (for non-streaming fs ops). Callers serialize multi-transaction fs
// sequences with withFSLock.
func (d *Device) usb2pTxnRequest(ctx context.Context, reqFrame []byte) (usb2p.Header, []byte, error) {
	h, payloads, err := d.usb2pRequest(ctx, reqFrame, func(h usb2p.Header) bool {
		return h.Type == usb2p.TypeRSP
	})
	if err != nil {
		return usb2p.Header{}, nil, err
	}
	var payload []byte
	if len(payloads) > 0 {
		payload = payloads[len(payloads)-1]
	}
	return h, payload, nil
}

// usb2pListFiles implements ReadDirectory: OPENDIR, paged READDIR until LAST,
// then CLOSEDIR. Caller must hold withFSLock.
func (d *Device) usb2pListFiles(ctx context.Context, path string) ([]devices.DirEntry, error) {
	openReq, err := usb2p.OpenDirRequest(path, d.usb2pNextTxnID())
	if err != nil {
		return nil, err
	}
	h, payload, err := d.usb2pTxnRequest(ctx, openReq)
	if err != nil {
		return nil, d.FatalError(err)
	}
	if h.Type == usb2p.TypeNAK || h.Status != usb2p.StatusOK {
		return nil, d.NonFatalError(fmt.Errorf("opendir %q: %s", path, usb2p.StatusString(h.Status)))
	}
	dirHandle, err := usb2p.ParseU32(payload)
	if err != nil {
		return nil, d.FatalError(fmt.Errorf("opendir %q: %w", path, err))
	}

	// Always attempt CLOSEDIR, even on error, to release the single dir slot.
	defer func() {
		closeReq := usb2p.CloseDirRequest(dirHandle, d.usb2pNextTxnID())
		_, _, _ = d.usb2pTxnRequest(ctx, closeReq)
	}()

	var entries []devices.DirEntry
	for {
		if err := ctx.Err(); err != nil {
			return nil, d.FatalError(err)
		}
		txnID := d.usb2pNextTxnID()
		readReq := usb2p.ReadDirRequest(dirHandle, usb2p.MaxTXDATPayload, txnID)

		// RSP(bytes-to-follow u32) then one DAT batch.
		var (
			gotRSP bool
			avail  uint32
			last   bool
		)
		terr := d.usb2pTransact(ctx, readReq, txnID, func(h usb2p.Header, payload []byte) (bool, error) {
			if !gotRSP {
				if h.Type != usb2p.TypeRSP || h.Status != usb2p.StatusOK {
					return false, fmt.Errorf("readdir: %s", usb2p.StatusString(h.Status))
				}
				a, err := usb2p.ParseU32(payload)
				if err != nil {
					return false, fmt.Errorf("readdir: %w", err)
				}
				avail = a
				gotRSP = true
				return false, nil
			}
			if h.Type != usb2p.TypeDAT {
				return false, fmt.Errorf("readdir: expected DAT, got type %d", h.Type)
			}
			if uint32(len(payload)) != avail {
				return false, fmt.Errorf("readdir: bytes-to-follow %d != DAT %d", avail, len(payload))
			}
			batch, err := usb2p.ParseDirBatch(payload)
			if err != nil {
				return false, fmt.Errorf("readdir: %w", err)
			}
			for _, e := range batch {
				entries = append(entries, devices.DirEntry{Name: string(e.Name), Type: dirEntryType(e)})
			}
			last = h.Flags&usb2p.FlagLAST != 0
			return true, nil
		})
		if terr != nil {
			return nil, d.NonFatalError(terr)
		}
		if last {
			break
		}
	}
	return entries, nil
}

func dirEntryType(e usb2p.DirEntry) sni.DirEntryType {
	if e.IsDir() {
		return sni.DirEntryType_Directory
	}
	return sni.DirEntryType_File
}

// usb2pSimplePathOp issues a single path-based REQ (MKDIR/UNLINK/…) and checks
// the RSP status. Caller must hold withFSLock.
func (d *Device) usb2pSimplePathOp(ctx context.Context, name string, reqFrame []byte) error {
	h, _, err := d.usb2pTxnRequest(ctx, reqFrame)
	if err != nil {
		return d.FatalError(fmt.Errorf("%s: %w", name, err))
	}
	if h.Type == usb2p.TypeNAK || h.Status != usb2p.StatusOK {
		return d.NonFatalError(fmt.Errorf("%s: %s", name, usb2p.StatusString(h.Status)))
	}
	return nil
}

func (d *Device) usb2pMkdir(ctx context.Context, path string) error {
	req, err := usb2p.MkdirRequest(path, d.usb2pNextTxnID())
	if err != nil {
		return err
	}
	return d.usb2pSimplePathOp(ctx, "mkdir", req)
}

func (d *Device) usb2pUnlink(ctx context.Context, path string) error {
	req, err := usb2p.UnlinkRequest(path, d.usb2pNextTxnID())
	if err != nil {
		return err
	}
	return d.usb2pSimplePathOp(ctx, "unlink", req)
}

func (d *Device) usb2pRename(ctx context.Context, oldPath, newPath string) error {
	req, err := usb2p.RenameRequest(oldPath, newPath, d.usb2pNextTxnID())
	if err != nil {
		return err
	}
	return d.usb2pSimplePathOp(ctx, "rename", req)
}

func (d *Device) usb2pBoot(ctx context.Context, path string) error {
	req, err := usb2p.BootRequest(path, d.usb2pNextTxnID())
	if err != nil {
		return err
	}
	return d.usb2pSimplePathOp(ctx, "boot", req)
}

// usb2pGetFile implements GetFile: FOPEN(read), FREAD pages until the file is
// read, then FCLOSE. Caller must hold withFSLock.
func (d *Device) usb2pGetFile(ctx context.Context, path string, w io.Writer, sizeReceived devices.SizeReceivedFunc, progress devices.ProgressReportFunc) (uint32, error) {
	openReq, err := usb2p.FOpenRequest(path, usb2p.FModeRead, 0, d.usb2pNextTxnID())
	if err != nil {
		return 0, err
	}
	h, payload, err := d.usb2pTxnRequest(ctx, openReq)
	if err != nil {
		return 0, d.FatalError(err)
	}
	if h.Type == usb2p.TypeNAK || h.Status != usb2p.StatusOK {
		return 0, d.NonFatalError(fmt.Errorf("getfile open %q: %s", path, usb2p.StatusString(h.Status)))
	}
	fi, err := usb2p.ParseFOpen(payload)
	if err != nil {
		return 0, d.FatalError(fmt.Errorf("getfile open %q: %w", path, err))
	}
	defer func() {
		_, _, _ = d.usb2pTxnRequest(ctx, usb2p.FCloseRequest(fi.Handle, d.usb2pNextTxnID()))
	}()

	size := uint32(fi.Size)
	if sizeReceived != nil {
		sizeReceived(size)
	}
	if progress != nil {
		progress(0, size)
	}

	received := uint32(0)
	for received < size {
		if err := ctx.Err(); err != nil {
			return received, d.FatalError(err)
		}
		want := size - received
		if want > usb2p.MaxTXDATPayload {
			want = usb2p.MaxTXDATPayload
		}

		txnID := d.usb2pNextTxnID()
		req := usb2p.FReadRequest(fi.Handle, uint64(received), uint64(want), txnID)

		// RSP(bytes-to-follow u64) then DAT stream until LAST.
		var (
			gotRSP   bool
			avail    uint64
			nonfatal error
		)
		terr := d.usb2pTransact(ctx, req, txnID, func(h usb2p.Header, payload []byte) (bool, error) {
			if !gotRSP {
				if h.Type != usb2p.TypeRSP || h.Status != usb2p.StatusOK {
					return false, fmt.Errorf("fread: %s", usb2p.StatusString(h.Status))
				}
				a, err := usb2p.ParseU64(payload)
				if err != nil {
					return false, fmt.Errorf("fread: %w", err)
				}
				avail = a
				gotRSP = true
				return avail == 0, nil // EOF short read: no DAT follows
			}
			if h.Type != usb2p.TypeDAT {
				return false, fmt.Errorf("fread: expected DAT, got type %d", h.Type)
			}
			if _, werr := w.Write(payload); werr != nil {
				nonfatal = werr
				return true, werr
			}
			received += uint32(len(payload))
			if progress != nil {
				progress(received, size)
			}
			return h.Flags&usb2p.FlagLAST != 0, nil
		})
		if terr != nil {
			if nonfatal != nil {
				return received, d.NonFatalError(nonfatal)
			}
			return received, d.NonFatalError(terr)
		}
		if avail == 0 {
			break // short read at EOF
		}
	}
	return received, nil
}

// usb2pPutFile implements PutFile: FOPEN(create-always|write), FWRITE inline
// chunks until the source is exhausted, then FSYNC + FCLOSE. Caller must hold
// withFSLock.
func (d *Device) usb2pPutFile(ctx context.Context, path string, size uint32, r io.Reader, progress devices.ProgressReportFunc) (uint32, error) {
	openReq, err := usb2p.FOpenRequest(path, usb2p.FModeWrite|usb2p.FModeCreateAlways, 0, d.usb2pNextTxnID())
	if err != nil {
		return 0, err
	}
	h, payload, err := d.usb2pTxnRequest(ctx, openReq)
	if err != nil {
		return 0, d.FatalError(err)
	}
	if h.Type == usb2p.TypeNAK || h.Status != usb2p.StatusOK {
		return 0, d.NonFatalError(fmt.Errorf("putfile open %q: %s", path, usb2p.StatusString(h.Status)))
	}
	fi, err := usb2p.ParseFOpen(payload)
	if err != nil {
		return 0, d.FatalError(fmt.Errorf("putfile open %q: %w", path, err))
	}
	defer func() {
		_, _, _ = d.usb2pTxnRequest(ctx, usb2p.FCloseRequest(fi.Handle, d.usb2pNextTxnID()))
	}()

	buf := make([]byte, usb2p.FWriteMaxInline)
	written := uint32(0)
	if progress != nil {
		progress(0, size)
	}
	for {
		if err := ctx.Err(); err != nil {
			return written, d.FatalError(err)
		}
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			wreq, err := usb2p.FWriteRequest(fi.Handle, uint64(written), buf[:n], d.usb2pNextTxnID())
			if err != nil {
				return written, err
			}
			wh, _, werr := d.usb2pTxnRequest(ctx, wreq)
			if werr != nil {
				return written, d.FatalError(werr)
			}
			if wh.Type == usb2p.TypeNAK || wh.Status != usb2p.StatusOK {
				return written, d.NonFatalError(fmt.Errorf("fwrite: %s", usb2p.StatusString(wh.Status)))
			}
			written += uint32(n)
			if progress != nil {
				progress(written, size)
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return written, d.NonFatalError(rerr)
		}
	}

	// FSYNC to flush before close.
	if sh, _, err := d.usb2pTxnRequest(ctx, usb2p.FSyncRequest(fi.Handle, d.usb2pNextTxnID())); err != nil {
		return written, d.FatalError(err)
	} else if sh.Type == usb2p.TypeNAK || sh.Status != usb2p.StatusOK {
		return written, d.NonFatalError(fmt.Errorf("fsync: %s", usb2p.StatusString(sh.Status)))
	}
	return written, nil
}
