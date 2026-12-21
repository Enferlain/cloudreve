package manager

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/stretchr/testify/require"
)

func TestMergeByteRanges(t *testing.T) {
	tests := []struct {
		name   string
		ranges [][2]int64
		start  int64
		end    int64
		want   [][2]int64
	}{
		{"empty", nil, 0, 10, [][2]int64{{0, 10}}},
		{"append gap", [][2]int64{{0, 10}}, 20, 30, [][2]int64{{0, 10}, {20, 30}}},
		{"prepend gap", [][2]int64{{20, 30}}, 0, 10, [][2]int64{{0, 10}, {20, 30}}},
		{"adjacent merge", [][2]int64{{0, 10}}, 10, 20, [][2]int64{{0, 20}}},
		{"bridge two", [][2]int64{{0, 10}, {20, 30}}, 10, 20, [][2]int64{{0, 30}}},
		{"contained", [][2]int64{{0, 30}}, 5, 15, [][2]int64{{0, 30}}},
		{"extend right", [][2]int64{{0, 10}}, 5, 20, [][2]int64{{0, 20}}},
		{"extend left", [][2]int64{{10, 20}}, 0, 15, [][2]int64{{0, 20}}},
		{"middle gap", [][2]int64{{0, 5}, {30, 40}}, 10, 20, [][2]int64{{0, 5}, {10, 20}, {30, 40}}},
		{"merge all", [][2]int64{{0, 5}, {10, 15}, {20, 25}}, 4, 21, [][2]int64{{0, 25}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeByteRanges(tt.ranges, tt.start, tt.end)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestRangesCoverFull(t *testing.T) {
	if !rangesCoverFull([][2]int64{{0, 100}}, 100) {
		t.Fatal("expected full coverage")
	}
	if rangesCoverFull([][2]int64{{0, 99}}, 100) {
		t.Fatal("partial coverage reported as full")
	}
	if rangesCoverFull([][2]int64{{0, 50}, {50, 100}}, 100) {
		t.Fatal("unmerged intervals should not report full coverage")
	}
	if rangesCoverFull(nil, 100) {
		t.Fatal("empty intervals reported as full")
	}
}

func newRangedSession(id string, size int64) fs.UploadSession {
	return fs.UploadSession{
		Props: &fs.UploadProps{
			UploadSessionID: id,
			Size:            size,
			ExpireAt:        time.Now().Add(time.Hour),
		},
	}
}

func TestMarkRangeUploaded(t *testing.T) {
	ctx := context.Background()
	m := &manager{kv: cache.NewMemoStore("", nil)}
	session := newRangedSession("test-range-session", 100)
	if err := m.kv.Set(UploadSessionCachePrefix+"test-range-session", session, 60); err != nil {
		t.Fatal(err)
	}

	// Out-of-order arrival: second half first.
	all, err := m.MarkRangeUploaded(ctx, &session, 50, 50)
	if err != nil {
		t.Fatal(err)
	}
	if all {
		t.Fatal("reported complete after only second half")
	}

	all, err = m.MarkRangeUploaded(ctx, &session, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if !all {
		t.Fatal("expected complete after full coverage")
	}

	// Session record carries merged coverage.
	raw, ok := m.kv.Get(UploadSessionCachePrefix + "test-range-session")
	if !ok {
		t.Fatal("session missing from KV")
	}
	stored := raw.(fs.UploadSession)
	if len(stored.RangesReceived) != 1 || stored.RangesReceived[0] != [2]int64{0, 100} {
		t.Fatalf("unexpected ranges: %v", stored.RangesReceived)
	}
}

func TestMarkRangeUploadedGap(t *testing.T) {
	ctx := context.Background()
	m := &manager{kv: cache.NewMemoStore("", nil)}
	session := newRangedSession("test-gap-session", 100)
	if err := m.kv.Set(UploadSessionCachePrefix+"test-gap-session", session, 60); err != nil {
		t.Fatal(err)
	}

	for _, r := range [][2]int64{{0, 40}, {60, 100}} {
		all, err := m.MarkRangeUploaded(ctx, &session, r[0], r[1]-r[0])
		if err != nil {
			t.Fatal(err)
		}
		if all {
			t.Fatal("reported complete with a gap in coverage")
		}
	}
}

func TestMarkRangeUploadedMissingSession(t *testing.T) {
	ctx := context.Background()
	m := &manager{kv: cache.NewMemoStore("", nil)}
	session := newRangedSession("gone", 100)

	all, err := m.MarkRangeUploaded(ctx, &session, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if all {
		t.Fatal("missing session reported complete")
	}
}

func TestMarkRangeUploadedConcurrentCompletion(t *testing.T) {
	ctx := context.Background()
	m := &manager{kv: cache.NewMemoStore("", nil)}
	session := newRangedSession("concurrent-range", 100)
	require.NoError(t, m.kv.Set(UploadSessionCachePrefix+"concurrent-range", session, 60))

	// First half uploaded.
	all, err := m.MarkRangeUploaded(ctx, &session, 0, 50)
	require.NoError(t, err)
	require.False(t, all)

	// Concurrent second-half callers: exactly one must win completion.
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := session
			done, err := m.MarkRangeUploaded(ctx, &s, 50, 50)
			require.NoError(t, err)
			if done {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int32(1), winners.Load())
}

// TestCreateUploadSessionMalformedSession covers externally injected upload
// sessions (slave RPC / stateless path): fields that PrepareUpload would
// normally populate must be validated instead of nil-dereferenced.
func TestCreateUploadSessionMalformedSession(t *testing.T) {
	m := &manager{}
	req := &fs.UploadRequest{Props: &fs.UploadProps{}}
	uri, err := fs.NewUriFromString("cloudreve://0/f.txt")
	require.NoError(t, err)

	cases := map[string]*fs.UploadSession{
		"empty session":    {},
		"missing uri":      {Props: &fs.UploadProps{}, Policy: &ent.StoragePolicy{Settings: &types.PolicySetting{}}},
		"missing policy":   {Props: &fs.UploadProps{Uri: uri}},
		"missing settings": {Props: &fs.UploadProps{Uri: uri}, Policy: &ent.StoragePolicy{}},
	}

	for name, session := range cases {
		t.Run(name, func(t *testing.T) {
			require.NotPanics(t, func() {
				_, err := m.CreateUploadSession(context.Background(), req, fs.WithUploadSession(session))
				require.Error(t, err)
				appErr, ok := err.(serializer.AppError)
				require.True(t, ok, "expected serializer.AppError, got %T", err)
				require.Equal(t, serializer.CodeParamErr, appErr.ErrCode())
			})
		})
	}
}

// TestOnUploadFailedStatelessDriverError ensures the cleanup hook does not
// dereference a nil driver when GetStorageDriver fails (previously panicked).
func TestOnUploadFailedStatelessDriverError(t *testing.T) {
	logger := logging.NewConsoleLogger(logging.LevelError)
	cfg, err := conf.NewIniConfigProvider(filepath.Join(t.TempDir(), "conf.ini"), logger)
	require.NoError(t, err)

	m := &manager{l: logger, config: cfg, stateless: true}
	session := &fs.UploadSession{
		Props:  &fs.UploadProps{SavePath: "uploads/blob.bin", UploadSessionID: "s"},
		Policy: &ent.StoragePolicy{Type: "bogus", Settings: &types.PolicySetting{}},
	}

	require.NotPanics(t, func() {
		m.OnUploadFailed(context.Background(), session)
	})
}

// TestOnUploadFailedStatelessNilProps guards the slave-side cleanup path
// against sessions that never made it past validation.
func TestOnUploadFailedStatelessNilProps(t *testing.T) {
	logger := logging.NewConsoleLogger(logging.LevelError)
	cfg, err := conf.NewIniConfigProvider(filepath.Join(t.TempDir(), "conf.ini"), logger)
	require.NoError(t, err)

	m := &manager{l: logger, config: cfg, stateless: true}
	require.NotPanics(t, func() {
		m.OnUploadFailed(context.Background(), &fs.UploadSession{})
		m.OnUploadFailed(context.Background(), nil)
	})
}

func TestReleaseUploadFinalizationChecksLeaseOwner(t *testing.T) {
	ctx := context.Background()
	kv := cache.NewMemoStore("", logging.NewConsoleLogger(logging.LevelError))
	m := &manager{kv: kv}

	s1 := fs.UploadSession{
		Props: &fs.UploadProps{
			UploadSessionID: "lease-owner-test",
			Size:            100,
			ExpireAt:        time.Now().Add(time.Hour),
		},
		ChunkSize: 100,
	}
	require.NoError(t, kv.Set(UploadSessionCachePrefix+s1.Props.UploadSessionID, s1, 3600))

	// Worker A claims finalization.
	wonA, err := m.MarkChunkUploaded(ctx, &s1, 0)
	require.NoError(t, err)
	require.True(t, wonA)
	require.False(t, s1.FinalizingAt.IsZero())

	// Simulate lease expiry and Worker B reclaiming finalization.
	raw, ok := kv.Get(UploadSessionCachePrefix + s1.Props.UploadSessionID)
	require.True(t, ok)
	expired := raw.(fs.UploadSession)
	expired.FinalizingAt = time.Now().Add(-10 * time.Minute)
	require.NoError(t, kv.Set(UploadSessionCachePrefix+s1.Props.UploadSessionID, expired, 3600))

	s2 := s1
	s2.FinalizingAt = time.Time{}
	wonB, err := m.MarkChunkUploaded(ctx, &s2, 0)
	require.NoError(t, err)
	require.True(t, wonB)
	require.False(t, s2.FinalizingAt.Equal(s1.FinalizingAt))

	// Stalled Worker A fails and calls releaseUploadFinalization: MUST NOT clear Worker B's lease.
	m.releaseUploadFinalization(&s1)
	afterA, ok := kv.Get(UploadSessionCachePrefix + s1.Props.UploadSessionID)
	require.True(t, ok)
	cur := afterA.(fs.UploadSession)
	require.True(t, cur.Finalizing)
	require.True(t, cur.FinalizingAt.Equal(s2.FinalizingAt))

	// Worker B fails and calls releaseUploadFinalization: MUST clear its own lease.
	m.releaseUploadFinalization(&s2)
	afterB, ok := kv.Get(UploadSessionCachePrefix + s1.Props.UploadSessionID)
	require.True(t, ok)
	cur = afterB.(fs.UploadSession)
	require.False(t, cur.Finalizing)
	require.True(t, cur.FinalizingAt.IsZero())
}
