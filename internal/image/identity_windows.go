//go:build windows

package image

import (
	"encoding/binary"

	"golang.org/x/sys/windows"
)

// fileIdentity identifies the exact file at path: volume, file index, size,
// last-write time and the file's last update sequence number (USN). Windows
// lets a process set every timestamp of a file back, the change time
// included, so the USN takes the part ctime has on Unix: NTFS advances it on
// every write, truncate, attribute change or rename and no process can set
// it. Without a USN journal on the volume there is no such number, and the
// disk is hashed every time instead.
//
// NTFS writes a new USN at the first change made through a handle and again
// when that handle closes, not at every later write through it. A process
// that wrote through a handle before the disk was verified, kept the handle
// open, wrote again and reset the times would go unseen until it closed the
// handle. Only the owner of the store can hold such a handle, because jerboad
// closes its store directories to everyone else (cmd/jerboad
// restrictDataDirs), and that user can already replace the disk outright.
func fileIdentity(path string) (diskIdentity, bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return diskIdentity{}, false
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return diskIdentity{}, false
	}
	defer windows.CloseHandle(h) //nolint:errcheck // read-only handle; nothing to flush

	var fi windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &fi) != nil {
		return diskIdentity{}, false
	}
	usn, ok := fileUSN(h)
	if !ok {
		return diskIdentity{}, false
	}
	return diskIdentity{
		Dev:   uint64(fi.VolumeSerialNumber),
		Ino:   uint64(fi.FileIndexHigh)<<32 | uint64(fi.FileIndexLow),
		Size:  int64(fi.FileSizeHigh)<<32 | int64(fi.FileSizeLow),
		ModNs: fi.LastWriteTime.Nanoseconds(),
		Usn:   usn,
	}, true
}

// fileUSN reads the USN of the open file from its USN_RECORD (version 2 on
// NTFS, 3 on ReFS). It reports false when the volume keeps no journal, which
// shows as a zero USN or as the request failing.
func fileUSN(h windows.Handle) (int64, bool) {
	var buf [1024]byte
	var n uint32
	err := windows.DeviceIoControl(h, windows.FSCTL_READ_FILE_USN_DATA, nil, 0,
		&buf[0], uint32(len(buf)), &n, nil)
	if err != nil || n < 8 {
		return 0, false
	}
	// RecordLength (4), MajorVersion (2), MinorVersion (2), then the file
	// and parent references: 8 bytes each in version 2, 16 in version 3.
	off := 0
	switch binary.LittleEndian.Uint16(buf[4:6]) {
	case 2:
		off = 8 + 8 + 8
	case 3:
		off = 8 + 16 + 16
	default:
		return 0, false
	}
	if int(n) < off+8 {
		return 0, false
	}
	usn := int64(binary.LittleEndian.Uint64(buf[off : off+8])) //nolint:gosec // a USN is a signed 64-bit value
	return usn, usn > 0
}
