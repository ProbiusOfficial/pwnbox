package rootfs

import (
	"fmt"
	"io"
	"os"
	"time"
)

// newc (SVR4 ASCII) cpio 070701 — minimal writer for initramfs.

const (
	cpioTypeDir = 0o040000
	cpioTypeReg = 0o100000
	cpioTypeLnk = 0o120000
)

type newcWriter struct {
	w   io.Writer
	ino uint64
}

func newNewcWriter(w io.Writer) *newcWriter {
	return &newcWriter{w: w}
}

// Close writes the TRAILER!!! record.
func (nw *newcWriter) Close() error {
	return nw.writeEntry("TRAILER!!!", uint32(cpioTypeDir|0755), nil, time.Unix(0, 0))
}

func (nw *newcWriter) writeDir(name string, mode os.FileMode, mtime time.Time) error {
	m := uint32(cpioTypeDir) | uint32(mode&0777) | 0555
	return nw.writeEntry(name, m, nil, mtime)
}

func (nw *newcWriter) writeSymlink(name, target string, mtime time.Time) error {
	m := uint32(cpioTypeLnk | 0777)
	return nw.writeEntry(name, m, []byte(target), mtime)
}

func (nw *newcWriter) writeFile(name string, data []byte, mode os.FileMode, mtime time.Time) error {
	m := uint32(cpioTypeReg) | uint32(mode&0777)
	return nw.writeEntry(name, m, data, mtime)
}

// cpioHdrLen is the fixed size of a newc header ("070701" magic + 13 * 8-char hex fields).
const cpioHdrLen = 110

func (nw *newcWriter) writeEntry(name string, mode uint32, body []byte, mtime time.Time) error {
	nw.ino++
	ino := nw.ino
	if mtime.IsZero() {
		mtime = time.Unix(0, 0)
	}
	mt := uint64(mtime.Unix())
	sz := uint64(len(body))
	ns := uint64(len(name)) + 1
	var check uint64

	hdr := fmt.Sprintf("070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x",
		ino, uint64(mode), 0, 0, 1, mt, sz, 0, 0, 0, 0, ns, check)
	if _, err := io.WriteString(nw.w, hdr); err != nil {
		return err
	}
	// newc requires (header + name + null) to be 4-byte aligned from the entry start.
	nameWithNull := append([]byte(name), 0)
	namePad := (4 - ((cpioHdrLen + len(nameWithNull)) % 4)) % 4
	if err := writePadded(nw.w, nameWithNull, namePad); err != nil {
		return err
	}
	if len(body) > 0 {
		bodyPad := (4 - (len(body) % 4)) % 4
		if err := writePadded(nw.w, body, bodyPad); err != nil {
			return err
		}
	}
	return nil
}

func writePadded(w io.Writer, b []byte, pad int) error {
	if _, err := w.Write(b); err != nil {
		return err
	}
	if pad <= 0 {
		return nil
	}
	zeros := []byte{0, 0, 0}
	_, err := w.Write(zeros[:pad])
	return err
}
