package wheel

import (
	"archive/zip"
	"encoding/binary"
	"fmt"
	"io"
)

const (
	// maxEntries caps the entries of a wheel or zip sdist, data files included. The
	// largest wheel measured has 59,585 entries.
	maxEntries = 120_000

	// maxDirectoryBytes caps the bytes after the start of the central directory.
	// archive/zip allocates a File for every record it can parse there, whatever
	// count the end record claims, so this bounds the heap that opening an archive
	// takes: a record is at least 46 bytes. The largest directory measured is 5.6 MiB.
	maxDirectoryBytes = 16 << 20

	// entryWeight is the heap that one central directory record holds while a
	// package is extracted: its File, its name and the key of a kept file.
	entryWeight = 256

	// maxEntryName and maxEntrySegments reject names no real package has. The
	// longest name measured is 163 bytes and the deepest path has 13 segments.
	maxEntryName     = 1024
	maxEntrySegments = 32

	// maxTopLevelTxt caps a top_level.txt. Real ones list a few names.
	maxTopLevelTxt = 64 << 10

	eocdSignature      = 0x06054b50
	eocdLen            = 22
	eocdSearch         = 1<<16 - 1 + eocdLen // The comment is at most 65535 bytes.
	eocd64LocSignature = 0x07064b50
	eocd64LocLen       = 20
	eocd64Signature    = 0x06064b50
	eocd64Len          = 56
)

// openZip opens a zip archive after its end record shows that the directory is
// small enough to hold. archive/zip reads the whole directory before it returns, so
// a cap after the call comes too late.
func openZip(ra io.ReaderAt, size int64) (*zip.Reader, error) {
	if err := checkDirectory(ra, size); err != nil {
		return nil, fmt.Errorf("opening zip: %w", err)
	}
	r, err := zip.NewReader(ra, size)
	if err != nil {
		return nil, fmt.Errorf("opening zip: %w", err)
	}
	if len(r.File) > maxEntries {
		return nil, fmt.Errorf("zip has %d entries (max %d): %w", len(r.File), maxEntries, ErrTooLarge)
	}
	return r, nil
}

// checkDirectory reads the end record, and the zip64 end record when the archive
// has one, and returns ErrTooLarge for a directory past the caps. An archive it
// cannot read the record of passes, and zip.NewReader reports the format error.
func checkDirectory(ra io.ReaderAt, size int64) error {
	if size < eocdLen {
		return nil
	}
	n := min(size, eocdSearch)
	tail := make([]byte, n)
	if _, err := ra.ReadAt(tail, size-n); err != nil && err != io.EOF {
		return err
	}
	// The same scan as archive/zip: the last signature whose comment fits.
	at := -1
	for i := len(tail) - eocdLen; i >= 0; i-- {
		if binary.LittleEndian.Uint32(tail[i:]) != eocdSignature {
			continue
		}
		if comment := int(binary.LittleEndian.Uint16(tail[i+20:])); i+eocdLen+comment <= len(tail) {
			at = i
			break
		}
	}
	if at < 0 {
		return nil
	}
	end := tail[at:]
	endOffset := size - n + int64(at)
	records := uint64(binary.LittleEndian.Uint16(end[10:]))
	dirSize := uint64(binary.LittleEndian.Uint32(end[12:]))
	dirOffset := uint64(binary.LittleEndian.Uint32(end[16:]))

	if records == 0xffff || dirSize == 0xffffffff || dirOffset == 0xffffffff {
		var err error
		records, dirSize, dirOffset, err = readDirectory64(ra, endOffset, records, dirSize, dirOffset)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil
		}
		if err != nil {
			return err
		}
	}

	if records > maxEntries {
		return fmt.Errorf("zip claims %d entries (max %d): %w", records, maxEntries, ErrTooLarge)
	}
	if dirOffset > uint64(size) {
		return nil
	}
	// archive/zip starts at the offset the record gives, or at the end record less
	// the directory size when the archive has bytes in front. Take the earlier.
	start := int64(dirOffset)
	if dirSize <= uint64(endOffset) {
		start = min(start, endOffset-int64(dirSize))
	}
	if dirSize > maxDirectoryBytes || size-start > maxDirectoryBytes {
		return fmt.Errorf("zip directory holds more than %d bytes: %w", maxDirectoryBytes, ErrTooLarge)
	}
	return nil
}

// readDirectory64 returns the directory fields of the zip64 end record, or the
// 32-bit fields when no zip64 record follows the locator.
func readDirectory64(ra io.ReaderAt, endOffset int64, records, dirSize, dirOffset uint64) (uint64, uint64, uint64, error) {
	locAt := endOffset - eocd64LocLen
	if locAt < 0 {
		return records, dirSize, dirOffset, nil
	}
	loc := make([]byte, eocd64LocLen)
	if _, err := ra.ReadAt(loc, locAt); err != nil {
		return 0, 0, 0, err
	}
	if binary.LittleEndian.Uint32(loc) != eocd64LocSignature {
		return records, dirSize, dirOffset, nil
	}
	recAt := binary.LittleEndian.Uint64(loc[8:])
	if recAt > uint64(locAt) {
		return records, dirSize, dirOffset, nil
	}
	rec := make([]byte, eocd64Len)
	if _, err := ra.ReadAt(rec, int64(recAt)); err != nil {
		return 0, 0, 0, err
	}
	if binary.LittleEndian.Uint32(rec) != eocd64Signature {
		return records, dirSize, dirOffset, nil
	}
	return binary.LittleEndian.Uint64(rec[32:]), binary.LittleEndian.Uint64(rec[40:]), binary.LittleEndian.Uint64(rec[48:]), nil
}

// entryNameOK reports whether a kept entry's name is one a real package can have.
func entryNameOK(name string) bool {
	if len(name) > maxEntryName {
		return false
	}
	segments := 1
	for i := 0; i < len(name); i++ {
		if name[i] == '/' {
			segments++
		}
	}
	return segments <= maxEntrySegments
}
