package fxpakpro

import (
	"context"
	"io"
	"sni/devices"
)

// withFSLock serializes a USB2P filesystem operation via usb2pSeq. The device
// has a single open-file/open-dir slot, so the handle-based ops (which span
// several transactions) must not interleave with another fs sequence.
func (d *Device) withFSLock() func() {
	d.usb2pSeq.Lock()
	return d.usb2pSeq.Unlock
}

func (d *Device) ReadDirectory(ctx context.Context, path string) ([]devices.DirEntry, error) {
	if d.usb2pMode {
		defer d.withFSLock()()
		return d.usb2pListFiles(ctx, path)
	}
	return d.listFiles(ctx, path)
}

func (d *Device) MakeDirectory(ctx context.Context, path string) error {
	if d.usb2pMode {
		defer d.withFSLock()()
		return d.usb2pMkdir(ctx, path)
	}
	return d.mkdir(ctx, path)
}

func (d *Device) RemoveFile(ctx context.Context, path string) error {
	if d.usb2pMode {
		defer d.withFSLock()()
		return d.usb2pUnlink(ctx, path)
	}
	return d.rm(ctx, path)
}

func (d *Device) RenameFile(ctx context.Context, path, newFilename string) error {
	if d.usb2pMode {
		defer d.withFSLock()()
		return d.usb2pRename(ctx, path, newFilename)
	}
	return d.mv(ctx, path, newFilename)
}

func (d *Device) PutFile(ctx context.Context, path string, size uint32, r io.Reader, progress devices.ProgressReportFunc) (n uint32, err error) {
	if d.usb2pMode {
		defer d.withFSLock()()
		return d.usb2pPutFile(ctx, path, size, r, progress)
	}
	n, err = d.putFile(ctx, path, size, r, progress)
	return
}

func (d *Device) GetFile(ctx context.Context, path string, w io.Writer, sizeReceived devices.SizeReceivedFunc, progress devices.ProgressReportFunc) (size uint32, err error) {
	if d.usb2pMode {
		defer d.withFSLock()()
		return d.usb2pGetFile(ctx, path, w, sizeReceived, progress)
	}
	size, err = d.getFile(ctx, path, w, sizeReceived, progress)
	return
}

func (d *Device) BootFile(ctx context.Context, path string) error {
	if d.usb2pMode {
		defer d.withFSLock()()
		return d.usb2pBoot(ctx, path)
	}
	return d.boot(ctx, path)
}
