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

func ntfsTicksToUnix(ticks uint64) time.Time {
	sec := int64(ticks/1e7) - ntfsEpochDiffSecs
	nsec := int64(ticks%1e7) * 100
	return time.Unix(sec, nsec).UTC()
}

// ExtractZipTimestamps recovers modification and optional source creation
// timestamps from ZIP extra fields emitted by Cloudreve and standard Windows /
// Info-ZIP tools. NTFS 0x000a (100ns precision, full range including pre-1970
// and epoch 0) takes precedence over Info-ZIP 0x5455 (signed int32 Unix
// seconds, UTC). Absent or zero fields return nil so unavailable timestamps
// are never fabricated.
func ExtractZipTimestamps(extra []byte) (modified *time.Time, sourceCreated *time.Time) {
	var ext54Mod, ext54Cr *time.Time
	var ntfsMod, ntfsCr *time.Time

	for len(extra) >= 4 {
		id := binary.LittleEndian.Uint16(extra[0:2])
		sz := int(binary.LittleEndian.Uint16(extra[2:4]))
		extra = extra[4:]
		if len(extra) < sz {
			break
		}
		data := extra[:sz]
		extra = extra[sz:]

		switch id {
		case zipNTFSExtraID:
			// 4 bytes reserved, followed by tag/size/value tuples.
			if len(data) < 4 {
				continue
			}
			pos := 4
			for pos+4 <= len(data) {
				tag := binary.LittleEndian.Uint16(data[pos : pos+2])
				tsz := int(binary.LittleEndian.Uint16(data[pos+2 : pos+4]))
				pos += 4
				if pos+tsz > len(data) {
					break
				}
				if tag == zipNTFSTagTime && tsz == 24 {
					mTicks := binary.LittleEndian.Uint64(data[pos : pos+8])
					cTicks := binary.LittleEndian.Uint64(data[pos+16 : pos+24])
					if mTicks > 0 {
						t := ntfsTicksToUnix(mTicks)
						ntfsMod = &t
					}
					if cTicks > 0 {
						t := ntfsTicksToUnix(cTicks)
						ntfsCr = &t
					}
				}
				pos += tsz
			}
		case zipExtTimeExtraID:
			if len(data) < 1 {
				continue
			}
			flags := data[0]
			pos := 1
			if flags&0x01 != 0 && pos+4 <= len(data) {
				// Info-ZIP 0x5455 stores signed 32-bit Unix seconds.
				sec := int64(int32(binary.LittleEndian.Uint32(data[pos : pos+4])))
				t := time.Unix(sec, 0).UTC()
				ext54Mod = &t
				pos += 4
			}
			if flags&0x02 != 0 && pos+4 <= len(data) {
				pos += 4 // skip atime
			}
			if flags&0x04 != 0 && pos+4 <= len(data) {
				sec := int64(int32(binary.LittleEndian.Uint32(data[pos : pos+4])))
				t := time.Unix(sec, 0).UTC()
				ext54Cr = &t
			}
		}
	}

	if ntfsMod != nil {
		modified = ntfsMod
	} else {
		modified = ext54Mod
	}
	if ntfsCr != nil {
		sourceCreated = ntfsCr
	} else {
		sourceCreated = ext54Cr
	}
	return modified, sourceCreated
}

// ApplyZipTimestamps encodes modification time (and optional source creation
// time) identically for CreateHeader and CreateRaw archive paths with maximum
// precision supported by the ZIP format:
//   - Legacy MS-DOS ModifiedDate/ModifiedTime in UTC (2s fallback, clamped to
//     1980-01-01 when pre-1980 to prevent year-2098 wraparound).
//   - Info-ZIP 0x5455 Extended Timestamp in UTC (signed int32 Unix seconds,
//     1s precision, emitted when within [MinInt32, MaxInt32], carrying optional
//     crtime flag 0x04 when also within [MinInt32, MaxInt32]).
//   - NTFS 0x000a Extra Field (100ns precision from 1601, including epoch 0,
//     pre-1970, post-2038, odd seconds, and optional ctime; atime is left 0
//     rather than fabricated).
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
		dosTime := modUTC
		// MS-DOS dates cannot represent years before 1980; clamp only the
		// legacy 2s DOS fallback so readers without NTFS 0x000a do not see a
		// wrapped year like 2098. NTFS 0x000a below keeps the exact 100ns time.
		if dosTime.Year() < 1980 {
			dosTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
		}
		h.SetModTime(dosTime)
		h.Modified = time.Time{}

		// Emit 0x5455 first (for POSIX/Info-ZIP readers) when representable
		// as signed 32-bit Unix seconds [MinInt32, MaxInt32].
		modUnix := modUTC.Unix()
		if modUnix >= math.MinInt32 && modUnix <= math.MaxInt32 {
			hasCr := sourceCreated != nil &&
				sourceCreated.UTC().Unix() >= math.MinInt32 &&
				sourceCreated.UTC().Unix() <= math.MaxInt32
			if hasCr {
				var buf [13]byte
				binary.LittleEndian.PutUint16(buf[0:2], zipExtTimeExtraID)
				binary.LittleEndian.PutUint16(buf[2:4], 9)
				buf[4] = 0x01 | 0x04 // ModTime + CrTime
				binary.LittleEndian.PutUint32(buf[5:9], uint32(int32(modUnix)))
				binary.LittleEndian.PutUint32(buf[9:13], uint32(int32(sourceCreated.UTC().Unix())))
				h.Extra = append(h.Extra, buf[:]...)
			} else {
				var buf [9]byte
				binary.LittleEndian.PutUint16(buf[0:2], zipExtTimeExtraID)
				binary.LittleEndian.PutUint16(buf[2:4], 5)
				buf[4] = 0x01 // ModTime only
				binary.LittleEndian.PutUint32(buf[5:9], uint32(int32(modUnix)))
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
