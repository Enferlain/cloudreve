package fs

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
			name:     "pre-1970 negative signed int32 unix time",
			modified: time.Date(1969, 12, 31, 23, 59, 59, 500000000, time.UTC),
			want0x54: true,
		},
		{
			name:     "post-2038 exceeds signed int32 omitted from 0x5455",
			modified: time.Date(2038, 1, 19, 3, 14, 8, 100, time.UTC),
			want0x54: false,
		},
		{
			name:     "pre-1901 exceeds signed int32 omitted from 0x5455",
			modified: time.Date(1901, 12, 13, 20, 45, 51, 0, time.UTC),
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
					require.Equal(t, tc.modified.UTC().Unix(), int64(int32(binary.LittleEndian.Uint32(ext54[1:5]))), "%s 0x5455 signed mtime", label)
					if tc.wantCr {
						require.Equal(t, byte(0x05), flags, "%s 0x5455 flags", label)
						require.Equal(t, tc.created.UTC().Unix(), int64(int32(binary.LittleEndian.Uint32(ext54[5:9]))), "%s 0x5455 signed crtime", label)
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

				gotMod, gotCr := ExtractZipTimestamps(zf.Extra)
				require.NotNil(t, gotMod, "%s ExtractZipTimestamps mod", label)
				require.True(t, gotMod.UTC().Equal(wantUTC), "%s extracted mod = %v, want %v", label, gotMod.UTC(), wantUTC)
				if tc.created != nil {
					require.NotNil(t, gotCr, "%s ExtractZipTimestamps cr", label)
					wantCr := tc.created.UTC().Truncate(100 * time.Nanosecond)
					require.True(t, gotCr.UTC().Equal(wantCr), "%s extracted cr = %v, want %v", label, gotCr.UTC(), wantCr)
				} else {
					require.Nil(t, gotCr, "%s extracted cr must be nil when absent", label)
				}
			}
		})
	}
}

func TestExtractZipTimestampsInfoZipOnlyAndExternalUnzip(t *testing.T) {
	// Info-ZIP 0x5455-only extra field with mtime + atime + crtime (flags=0x07),
	// including a negative signed int32 pre-1970 mtime (-3600 = 1969-12-31 23:00:00Z).
	modSec := int32(-3600)
	atSec := int32(1700000100)
	crSec := int32(-86400)
	var extra [17]byte
	binary.LittleEndian.PutUint16(extra[0:2], zipExtTimeExtraID)
	binary.LittleEndian.PutUint16(extra[2:4], 13)
	extra[4] = 0x07
	binary.LittleEndian.PutUint32(extra[5:9], uint32(modSec))
	binary.LittleEndian.PutUint32(extra[9:13], uint32(atSec))
	binary.LittleEndian.PutUint32(extra[13:17], uint32(crSec))

	gotMod, gotCr := ExtractZipTimestamps(extra[:])
	require.NotNil(t, gotMod)
	require.NotNil(t, gotCr)
	require.Equal(t, int64(modSec), gotMod.Unix())
	require.Equal(t, int64(crSec), gotCr.Unix())

	// Interoperability: externally generated Info-ZIP `zip` archive.
	if zipBin, err := exec.LookPath("zip"); err == nil {
		extDir := t.TempDir()
		srcFile := filepath.Join(extDir, "external.txt")
		extTime := time.Date(2022, 11, 9, 13, 15, 17, 0, time.UTC)
		require.NoError(t, os.WriteFile(srcFile, []byte("from-infozip"), 0o644))
		require.NoError(t, os.Chtimes(srcFile, extTime, extTime))
		extZip := filepath.Join(extDir, "external.zip")
		cmd := exec.Command(zipBin, "-j", "-q", extZip, srcFile)
		cmd.Env = append(os.Environ(), "TZ=America/New_York")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "external zip failed: %s", string(out))

		zr, err := zip.OpenReader(extZip)
		require.NoError(t, err)
		defer zr.Close()
		require.Len(t, zr.File, 1)
		em, _ := ExtractZipTimestamps(zr.File[0].Extra)
		require.NotNil(t, em, "external Info-ZIP archive should carry 0x5455")
		require.Equal(t, extTime.Unix(), em.Unix())
	}

	// Empty extra returns nil, nil.
	emptyMod, emptyCr := ExtractZipTimestamps(nil)
	require.Nil(t, emptyMod)
	require.Nil(t, emptyCr)

	// Real external `unzip` extraction test under UTC and non-UTC TZ.
	unzipBin, err := exec.LookPath("unzip")
	if err != nil {
		t.Skip("unzip binary not installed")
	}

	tmp := t.TempDir()
	zipPath := filepath.Join(tmp, "cloudreve.zip")
	srcMod := time.Date(2023, 7, 20, 14, 30, 5, 123456700, time.UTC)
	srcCr := time.Date(2019, 4, 3, 2, 1, 59, 654321000, time.UTC)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{Name: "doc.bin", Method: zip.Deflate}
	ApplyZipTimestamps(hdr, srcMod, &srcCr)
	w, err := zw.CreateHeader(hdr)
	require.NoError(t, err)
	_, err = w.Write([]byte("real-unzip-payload"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.NoError(t, os.WriteFile(zipPath, buf.Bytes(), 0o644))

	for _, tz := range []string{"UTC", "America/New_York"} {
		outDir := filepath.Join(tmp, "out-"+tz)
		require.NoError(t, os.MkdirAll(outDir, 0o755))
		cmd := exec.Command(unzipBin, "-q", "-o", zipPath, "-d", outDir)
		cmd.Env = append(os.Environ(), "TZ="+tz)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "unzip failed (TZ=%s): %s", tz, string(out))

		extracted := filepath.Join(outDir, "doc.bin")
		data, err := os.ReadFile(extracted)
		require.NoError(t, err)
		require.Equal(t, []byte("real-unzip-payload"), data)

		st, err := os.Stat(extracted)
		require.NoError(t, err)
		// Info-ZIP unzip restores 0x5455 UTC mtime at 1s precision (odd second preserved).
		require.Equal(t, srcMod.Unix(), st.ModTime().UTC().Unix(), "TZ=%s mtime=%v want=%v", tz, st.ModTime().UTC(), srcMod)
	}

	// Independent Windows-compatible NTFS 0x000a verification via Python zipfile.
	if pyBin, err := exec.LookPath("python3"); err == nil {
		script := `
import struct, sys, zipfile
with zipfile.ZipFile(sys.argv[1], 'r') as zf:
    info = zf.getinfo('doc.bin')
    assert zf.read('doc.bin') == b'real-unzip-payload'
    extra = info.extra
    pos, found = 0, False
    while pos + 4 <= len(extra):
        eid, sz = struct.unpack_from('<HH', extra, pos)
        data = extra[pos+4:pos+4+sz]
        pos += 4 + sz
        if eid == 0x000a:
            assert sz == 32
            res, tag, tsz, mt, at, ct = struct.unpack_from('<IHHQQQ', data, 0)
            assert res == 0 and tag == 1 and tsz == 24
            assert mt == int(sys.argv[2]), f"mt={mt}"
            assert at == 0, f"at={at}"
            assert ct == int(sys.argv[3]), f"ct={ct}"
            found = True
    assert found, "missing NTFS 0x000a extra field"
`
		cmd := exec.Command(pyBin, "-c", script, zipPath,
			strconv.FormatUint(unixToNTFSTicks(srcMod), 10),
			strconv.FormatUint(unixToNTFSTicks(srcCr), 10),
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "python3 NTFS verification failed: %s", string(out))
	}
}
