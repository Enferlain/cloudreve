package fs

import (
	"archive/zip"
	"encoding/binary"
	"math"
	"time"
)

const (
	zipExtTimeExtraID = 0x5455 // Info-ZIP Extended Timestamp (1s UTC)
	zipNTFSExtraID    = 0x000a // NTFS Extended Attribute (100ns UTC from 1601)
	zipNTFSTagTime    = 0x0001
	ntfsEpochDiffSecs = 11644473600 // seconds between 1601-01-01 and 1970-01-01
)

func unixToNTFSTicks(t time.Time) uint64 {
	u := t.UTC()
	sec := u.Unix()
	if sec < -ntfsEpochDiffSecs {
		return 0
	}
	return uint64(sec+ntfsEpochDiffSecs)*1e7 + uint64(u.Nanosecond()/100)
}

// ApplyZipTimestamps encodes modification time (and optional source creation
// time) identically for CreateHeader and CreateRaw archive paths with maximum
// precision supported by the ZIP format:
//   - Legacy MS-DOS ModifiedDate/ModifiedTime in UTC (2s fallback).
//   - Info-ZIP 0x5455 Extended Timestamp in UTC (1s precision, emitted when in
//     uint32 Unix range [0, 2^32-1], carrying optional crtime flag 0x04).
//   - NTFS 0x000a Extra Field (100ns precision from 1601, including epoch 0,
//     pre-1970, odd seconds, and optional ctime; atime is left 0 rather than
//     fabricated).
//
// h.Modified is cleared after populating DOS fields so zip.Writer.CreateHeader
// does not append a duplicate trailing 0x5455 field after 0x000a (which would
// truncate Go's zip.Reader back down to 1s precision).
func ApplyZipTimestamps(h *zip.FileHeader, modified time.Time, sourceCreated *time.Time) {
	if modified.IsZero() && sourceCreated == nil {
		return
	}
	if !modified.IsZero() {
		modUTC := modified.UTC()
		h.SetModTime(modUTC)
		h.Modified = time.Time{}

		// Emit 0x5455 first (for POSIX/Info-ZIP readers) when representable.
		modUnix := modUTC.Unix()
		if modUnix >= 0 && modUnix <= math.MaxUint32 {
			hasCr := sourceCreated != nil && sourceCreated.Unix() >= 0 && sourceCreated.Unix() <= math.MaxUint32
			if hasCr {
				var buf [13]byte
				binary.LittleEndian.PutUint16(buf[0:2], zipExtTimeExtraID)
				binary.LittleEndian.PutUint16(buf[2:4], 9)
				buf[4] = 0x01 | 0x04 // ModTime + CrTime
				binary.LittleEndian.PutUint32(buf[5:9], uint32(modUnix))
				binary.LittleEndian.PutUint32(buf[9:13], uint32(sourceCreated.UTC().Unix()))
				h.Extra = append(h.Extra, buf[:]...)
			} else {
				var buf [9]byte
				binary.LittleEndian.PutUint16(buf[0:2], zipExtTimeExtraID)
				binary.LittleEndian.PutUint16(buf[2:4], 5)
				buf[4] = 0x01 // ModTime only
				binary.LittleEndian.PutUint32(buf[5:9], uint32(modUnix))
				h.Extra = append(h.Extra, buf[:]...)
			}
		}
	}

	// Emit NTFS 0x000a second so 100ns precision takes precedence in Go's
	// archive/zip reader, 7-Zip, WinRAR, and Windows Explorer.
	var nbuf [36]byte
	binary.LittleEndian.PutUint16(nbuf[0:2], zipNTFSExtraID)
	binary.LittleEndian.PutUint16(nbuf[2:4], 32)
	// nbuf[4:8] reserved = 0
	binary.LittleEndian.PutUint16(nbuf[8:10], zipNTFSTagTime)
	binary.LittleEndian.PutUint16(nbuf[10:12], 24)
	if !modified.IsZero() {
		binary.LittleEndian.PutUint64(nbuf[12:20], unixToNTFSTicks(modified))
	}
	// nbuf[20:28] atime = 0 (not tracked; never fabricated)
	if sourceCreated != nil {
		binary.LittleEndian.PutUint64(nbuf[28:36], unixToNTFSTicks(*sourceCreated))
	}
	h.Extra = append(h.Extra, nbuf[:]...)
}
