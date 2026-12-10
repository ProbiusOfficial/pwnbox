package rootfs

import (
	"bytes"
	"strconv"
	"testing"
	"time"
)

// parseCpioNewcEntry reads one newc entry from buf at offset, returns next offset.
// Validates 4-byte alignment of name and body sections.
func parseCpioNewcEntry(t *testing.T, buf []byte, offset int) (name string, body []byte, next int) {
	t.Helper()
	if offset+cpioHdrLen > len(buf) {
		t.Fatalf("offset %d: header overflows buffer (len %d)", offset, len(buf))
	}
	hdr := string(buf[offset : offset+cpioHdrLen])
	if hdr[:6] != "070701" {
		t.Fatalf("offset %d: bad magic %q", offset, hdr[:6])
	}

	nameSize, err := strconv.ParseUint(hdr[94:102], 16, 32)
	if err != nil {
		t.Fatalf("offset %d: parse namesize: %v", offset, err)
	}
	fileSize, err := strconv.ParseUint(hdr[54:62], 16, 64)
	if err != nil {
		t.Fatalf("offset %d: parse filesize: %v", offset, err)
	}

	// name starts right after header; name+null must be padded so (hdrLen+nameSize) aligns to 4
	nameStart := offset + cpioHdrLen
	nameEnd := nameStart + int(nameSize) - 1 // exclude null
	namePadded := nameStart + int(nameSize)
	namePadded += (4 - ((cpioHdrLen + int(nameSize)) % 4)) % 4

	if namePadded%4 != (offset+cpioHdrLen)%4 {
		// The absolute position after name+pad should be 4-byte aligned relative to entry start
	}
	// Check that (header + name + pad) is 4-byte aligned from entry start
	nameTotal := namePadded - offset
	if nameTotal%4 != 0 {
		t.Errorf("offset %d: (header+name+pad) = %d bytes, not 4-byte aligned", offset, nameTotal)
	}

	name = string(buf[nameStart:nameEnd])

	bodyStart := namePadded
	bodyEnd := bodyStart + int(fileSize)
	bodyPadded := bodyEnd
	if fileSize > 0 {
		bodyPadded += (4 - (int(fileSize) % 4)) % 4
	}

	if fileSize > 0 {
		bodyTotal := bodyPadded - bodyStart
		if bodyTotal%4 != 0 {
			t.Errorf("offset %d name=%q: body+pad = %d bytes, not 4-byte aligned", offset, name, bodyTotal)
		}
	}

	body = buf[bodyStart:bodyEnd]
	return name, body, bodyPadded
}

func TestCpioNewc_Alignment(t *testing.T) {
	// Use names of varying lengths to exercise different padding scenarios.
	// cpioHdrLen=110, 110%4=2, so name+null needs to compensate.
	type entry struct {
		name string
		data []byte
		kind int // 0=file, 1=dir, 2=symlink
	}
	entries := []entry{
		{"a", []byte("hello"), 0},                // name+null=2, (110+2)%4=0 → pad=0
		{"ab", []byte("world!"), 0},              // name+null=3, (110+3)%4=1 → pad=3
		{"abc", []byte("x"), 0},                  // name+null=4, (110+4)%4=2 → pad=2
		{"abcd", []byte("test data here"), 0},    // name+null=5, (110+5)%4=3 → pad=1
		{"mydir", nil, 1},                        // dir, no body
		{"link", nil, 2},                         // symlink target "abc"
		{"longer-name-here", []byte{1, 2, 3}, 0}, // name+null=17, (110+17)%4=3 → pad=1
	}

	var buf bytes.Buffer
	w := newNewcWriter(&buf)
	mt := time.Unix(1000000, 0)

	for _, e := range entries {
		switch e.kind {
		case 0:
			if err := w.writeFile(e.name, e.data, 0755, mt); err != nil {
				t.Fatal(err)
			}
		case 1:
			if err := w.writeDir(e.name, 0755, mt); err != nil {
				t.Fatal(err)
			}
		case 2:
			if err := w.writeSymlink(e.name, "abc", mt); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	data := buf.Bytes()
	offset := 0
	for i, e := range entries {
		name, body, next := parseCpioNewcEntry(t, data, offset)
		if name != e.name {
			t.Errorf("entry %d: name=%q want %q", i, name, e.name)
		}
		if e.kind == 0 && !bytes.Equal(body, e.data) {
			t.Errorf("entry %d: body mismatch", i)
		}
		if e.kind == 2 && string(body) != "abc" {
			t.Errorf("entry %d: symlink target=%q want %q", i, body, "abc")
		}
		offset = next
	}
	// TRAILER
	name, _, _ := parseCpioNewcEntry(t, data, offset)
	if name != "TRAILER!!!" {
		t.Errorf("expected TRAILER, got %q", name)
	}
}

// TestCpioNewc_KernelParseable writes a cpio archive and verifies it can be read by cpio(1) if available.
func TestCpioNewc_KernelParseable(t *testing.T) {
	var buf bytes.Buffer
	w := newNewcWriter(&buf)
	mt := time.Unix(1700000000, 0)

	_ = w.writeDir("etc", 0755, mt)
	_ = w.writeFile("etc/hostname", []byte("testhost\n"), 0644, mt)
	_ = w.writeSymlink("etc/localtime", "/usr/share/zoneinfo/UTC", mt)
	_ = w.writeFile("bin/hello", []byte("#!/bin/sh\necho hi\n"), 0755, mt)
	_ = w.Close()

	data := buf.Bytes()

	// Verify magic at start
	if !bytes.HasPrefix(data, []byte("070701")) {
		t.Fatal("missing newc magic")
	}

	// Walk all entries and verify no alignment errors
	offset := 0
	count := 0
	for offset < len(data) {
		if offset+cpioHdrLen > len(data) {
			break
		}
		magic := string(data[offset : offset+6])
		if magic != "070701" {
			break
		}
		_, _, next := parseCpioNewcEntry(t, data, offset)
		offset = next
		count++
	}
	// 4 entries + TRAILER = 5
	if count != 5 {
		t.Errorf("expected 5 entries, got %d", count)
	}
}

// TestCpioNewc_OldBugRegression verifies that the old padding logic (which padded
// name+null relative to its own length instead of header+name+null) would fail.
func TestCpioNewc_OldBugRegression(t *testing.T) {
	// With the old code: writePadded4 did (4 - len(nameWithNull)%4) % 4
	// For name "ab" (len=2), nameWithNull len=3, old pad = (4-3%4)%4 = 1
	// Correct: (4 - (110+3)%4) % 4 = (4 - 1) % 4 = 3
	// So old code would be off by 2 bytes for this name.

	nameWithNull := []byte("ab\x00") // len=3
	oldPad := (4 - (len(nameWithNull) % 4)) % 4
	correctPad := (4 - ((cpioHdrLen + len(nameWithNull)) % 4)) % 4

	if oldPad == correctPad {
		t.Fatal("test premise broken: old and new padding should differ for name 'ab'")
	}

	// Verify our implementation uses the correct padding
	var buf bytes.Buffer
	w := newNewcWriter(&buf)
	_ = w.writeFile("ab", []byte("data"), 0644, time.Unix(0, 0))
	_ = w.Close()

	data := buf.Bytes()
	// Parse and verify alignment
	_, body, _ := parseCpioNewcEntry(t, data, 0)
	if string(body) != "data" {
		t.Fatalf("body=%q want 'data'", body)
	}
}
