package fs

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func parseExtraFields(extra []byte) map[uint16][]byte {
	out := make(map[uint16][]byte)
	for len(extra) >= 4 {
		id := binary.LittleEndian.Uint16(extra[0:2])
		sz := int(binary.LittleEndian.Uint16(extra[2:4]))
		if len(extra) < 4+sz {
			break
		}
		out[id] = extra[4 : 4+sz]
		extra = extra[4+sz:]
	}
	return out
}

func TestApplyZipTimestampsParityAndPrecision(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	srcCr := time.Date(2019, 4, 3, 2, 1, 59, 654321000, time.UTC)

	cases := []struct {
		name     string
		modified time.Time
		created  *time.Time
		want0x54 bool
		wantCr   bool
	}{
		{
			name:     "odd-second UTC",
			modified: time.Date(2023, 7, 20, 14, 30, 5, 0, time.UTC),
			want0x54: true,
		},
		{
			name:     "sub-second 100ns precision with source birth time",
			modified: time.Date(2024, 3, 11, 9, 15, 37, 123456700, time.UTC),
			created:  &srcCr,
			want0x54: true,
			wantCr:   true,
		},
		{
			name:     "non-UTC timezone normalized to UTC",
			modified: time.Date(2025, 11, 5, 22, 16, 7, 890123400, ist),
			want0x54: true,
		},
		{
			name:     "unix epoch zero",
			modified: time.Unix(0, 0).UTC(),
			want0x54: true,
		},
		{
			name:     "pre-1970 negative unix time",
			modified: time.Date(1969, 12, 31, 23, 59, 59, 500000000, time.UTC),
			want0x54: false,
		},
	}

	payload := []byte("zip-timestamp-precision-test-payload")
	var compressed bytes.Buffer
	fw, err := flate.NewWriter(&compressed, flate.DefaultCompression)
	require.NoError(t, err)
	_, err = fw.Write(payload)
	require.NoError(t, err)
	require.NoError(t, fw.Close())

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var seqBuf, rawBuf bytes.Buffer

			// 1. Sequential CreateHeader
			zwSeq := zip.NewWriter(&seqBuf)
			hSeq := &zip.FileHeader{Name: "entry.bin", Method: zip.Deflate}
			ApplyZipTimestamps(hSeq, tc.modified, tc.created)
			wSeq, err := zwSeq.CreateHeader(hSeq)
			require.NoError(t, err)
			_, err = wSeq.Write(payload)
			require.NoError(t, err)
			require.NoError(t, zwSeq.Close())

			// 2. Parallel CreateRaw
			zwRaw := zip.NewWriter(&rawBuf)
			hRaw := &zip.FileHeader{
				Name:               "entry.bin",
				Method:             zip.Deflate,
				CompressedSize64:   uint64(compressed.Len()),
				UncompressedSize64: uint64(len(payload)),
			}
			ApplyZipTimestamps(hRaw, tc.modified, tc.created)
			wRaw, err := zwRaw.CreateRaw(hRaw)
			require.NoError(t, err)
			_, err = wRaw.Write(compressed.Bytes())
			require.NoError(t, err)
			require.NoError(t, zwRaw.Close())

			for label, data := range map[string][]byte{"CreateHeader": seqBuf.Bytes(), "CreateRaw": rawBuf.Bytes()} {
				zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
				require.NoError(t, err, label)
				require.Len(t, zr.File, 1, label)
				zf := zr.File[0]

				rc, err := zf.Open()
				require.NoError(t, err, label)
				gotBytes, err := io.ReadAll(rc)
				require.NoError(t, rc.Close())
				require.NoError(t, err, label)
				require.Equal(t, payload, gotBytes, label)

				// Exact 100ns precision match via NTFS 0x000a.
				wantUTC := tc.modified.UTC().Truncate(100 * time.Nanosecond)
				require.True(t, zf.Modified.UTC().Equal(wantUTC), "%s modified = %v, want %v", label, zf.Modified.UTC(), wantUTC)

				extras := parseExtraFields(zf.Extra)
				ext54, has54 := extras[zipExtTimeExtraID]
				require.Equal(t, tc.want0x54, has54, "%s 0x5455 presence", label)
				if has54 {
					flags := ext54[0]
					require.Equal(t, uint32(tc.modified.UTC().Unix()), binary.LittleEndian.Uint32(ext54[1:5]), "%s 0x5455 mtime", label)
					if tc.wantCr {
						require.Equal(t, byte(0x05), flags, "%s 0x5455 flags", label)
						require.Equal(t, uint32(tc.created.UTC().Unix()), binary.LittleEndian.Uint32(ext54[5:9]), "%s 0x5455 crtime", label)
					} else {
						require.Equal(t, byte(0x01), flags, "%s 0x5455 flags", label)
					}
				}

				ntfs, hasNTFS := extras[zipNTFSExtraID]
				require.True(t, hasNTFS, "%s missing NTFS 0x000a", label)
				require.Len(t, ntfs, 32, "%s NTFS 0x000a len", label)
				// atime must remain 0 (never fabricated).
				require.Zero(t, binary.LittleEndian.Uint64(ntfs[16:24]), "%s NTFS atime must be 0", label)
				if tc.created != nil {
					require.Equal(t, unixToNTFSTicks(*tc.created), binary.LittleEndian.Uint64(ntfs[24:32]), "%s NTFS ctime", label)
				} else {
					require.Zero(t, binary.LittleEndian.Uint64(ntfs[24:32]), "%s NTFS ctime must be 0 when unavailable", label)
				}
			}
		})
	}
}
