package mediameta

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"unicode/utf8"

	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/driver"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager/entitysource"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/setting"
	"github.com/stretchr/testify/require"
)

type musicSizeSetting struct {
	setting.Provider
}

func (musicSizeSetting) MediaMetaMusicSizeLimit(context.Context) (int64, int64) {
	return 10 << 20, 10 << 20
}

type stubEntity struct {
	fs.Entity
	size int64
}

func (e stubEntity) Size() int64 { return e.size }

type bytesEntitySource struct {
	entitysource.EntitySource
	r      *bytes.Reader
	entity fs.Entity
}

func newBytesEntitySource(b []byte) *bytesEntitySource {
	return &bytesEntitySource{
		r:      bytes.NewReader(b),
		entity: stubEntity{size: int64(len(b))},
	}
}

func (b *bytesEntitySource) Close() error                                 { return nil }
func (b *bytesEntitySource) Read(p []byte) (int, error)                   { return b.r.Read(p) }
func (b *bytesEntitySource) Seek(offset int64, whence int) (int64, error) { return b.r.Seek(offset, whence) }
func (b *bytesEntitySource) ReadAt(p []byte, off int64) (int, error)      { return b.r.ReadAt(p, off) }
func (b *bytesEntitySource) Entity() fs.Entity                            { return b.entity }
func (b *bytesEntitySource) IsLocal() bool                                { return true }

// buildID3v1 builds a minimal 128-byte ID3v1 tag with arbitrary raw bytes.
func buildID3v1(title, artist, album []byte) []byte {
	buf := make([]byte, 128)
	copy(buf[0:3], "TAG")
	copy(buf[3:33], title)
	copy(buf[33:63], artist)
	copy(buf[63:93], album)
	copy(buf[93:97], "2001")
	buf[127] = 17 // Rock
	return buf
}

// buildID3v23Text builds a minimal ID3v2.3 tag containing text frames.
func buildID3v23Text(frames map[string][]byte) []byte {
	var body bytes.Buffer
	for id, payload := range frames {
		body.WriteString(id)
		_ = binary.Write(&body, binary.BigEndian, uint32(len(payload)))
		body.Write([]byte{0, 0}) // flags
		body.Write(payload)
	}
	sz := body.Len()
	synchsafe := []byte{
		byte((sz >> 21) & 0x7f),
		byte((sz >> 14) & 0x7f),
		byte((sz >> 7) & 0x7f),
		byte(sz & 0x7f),
	}
	var hdr bytes.Buffer
	hdr.WriteString("ID3")
	hdr.Write([]byte{3, 0, 0}) // v2.3.0
	hdr.Write(synchsafe)
	hdr.Write(body.Bytes())
	return hdr.Bytes()
}

func findMusicMeta(metas []driver.MediaMeta, key string) (string, bool) {
	for _, m := range metas {
		if m.Key == key {
			return m.Value, true
		}
	}
	return "", false
}

func TestSanitizeText(t *testing.T) {
	// Valid UTF-8 (including Hungarian & emoji) preserved unchanged.
	valid := "Árvíztűrő tükörfúrógép 🎵"
	require.Equal(t, valid, SanitizeText(valid))

	// Invalid UTF-8 bytes replaced with U+FFFD (never guessed as Windows-1250/Latin-1).
	rawWin1250 := "T\xfcz \xe9s v\xedz"
	got := SanitizeText(rawWin1250)
	require.True(t, utf8.ValidString(got))
	require.Equal(t, "T\uFFFDz \uFFFDs v\uFFFDz", got)

	// Embedded NUL bytes stripped while preserving valid surrounding UTF-8.
	withNul := "Hello\x00World\x00!"
	require.Equal(t, "HelloWorld!", SanitizeText(withNul))

	// Combined NUL + invalid UTF-8.
	both := "A\x00\xffB"
	require.Equal(t, "A\uFFFDB", SanitizeText(both))
}

func TestMusicExtractorLegacyAndMalformedTags(t *testing.T) {
	ctx := context.Background()
	ext := newMusicExtractor(musicSizeSetting{}, logging.NewConsoleLogger(logging.LevelError))

	// 1. ID3v2.3 ISO-8859-1 (enc=0): format specifies ISO-8859-1, decoded to valid UTF-8.
	isoFrame := append([]byte{0x00}, []byte("Caf\xe9")...) // "Café" in ISO-8859-1
	v23 := buildID3v23Text(map[string][]byte{
		"TIT2": isoFrame,
		"TPE1": append([]byte{0x03}, []byte("Árvíztűrő előadó")...),
		"TALB": append([]byte{0x03}, []byte("Bad\x00\xffAlbum")...),
	})
	src1 := newBytesEntitySource(v23)
	metas1, err := ext.Extract(ctx, "mp3", src1)
	require.NoError(t, err)

	title, ok := findMusicMeta(metas1, MusicTitle)
	require.True(t, ok)
	require.Equal(t, "Café", title)

	artist, ok := findMusicMeta(metas1, MusicArtist)
	require.True(t, ok)
	require.Equal(t, "Árvíztűrő előadó", artist)

	album, ok := findMusicMeta(metas1, MusicAlbum)
	require.True(t, ok)
	require.True(t, utf8.ValidString(album))
	require.Equal(t, "Bad\uFFFDAlbum", album)

	// 2. ID3v1 with legacy non-UTF-8 bytes (no encoding byte in format):
	// must NOT assume Hungarian/Windows-1250; replace invalid sequences with U+FFFD.
	v1 := buildID3v1(
		[]byte("M\xe1ria dal"),   // raw Latin-1 / Win-1250 byte 0xe1
		[]byte("Sz\xf6veg\xedr\xf3"),
		[]byte("T\xfcz"),
	)
	src2 := newBytesEntitySource(v1)
	metas2, err := ext.Extract(ctx, "mp3", src2)
	require.NoError(t, err)

	for _, key := range []string{MusicTitle, MusicArtist, MusicAlbum} {
		val, found := findMusicMeta(metas2, key)
		require.True(t, found, "expected %s", key)
		require.True(t, utf8.ValidString(val), "expected valid UTF-8 for %s, got %q", key, val)
		require.Contains(t, val, "\uFFFD", "expected U+FFFD replacement for %s", key)
	}

	// 3. ID3v1 with valid UTF-8 bytes preserved unchanged.
	v1Valid := buildID3v1([]byte("Őszi szél"), []byte("Előadó"), []byte("Album"))
	src3 := newBytesEntitySource(v1Valid)
	metas3, err := ext.Extract(ctx, "mp3", src3)
	require.NoError(t, err)
	v3Title, _ := findMusicMeta(metas3, MusicTitle)
	require.Equal(t, "Őszi szél", v3Title)
}
