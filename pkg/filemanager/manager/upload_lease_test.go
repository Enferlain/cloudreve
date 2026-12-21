package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/driver"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/stretchr/testify/require"
)

func TestFinalizationLeaseHeartbeatPreventsConcurrentReclaim(t *testing.T) {
	origLease := uploadFinalizationLease
	origHB := uploadFinalizationHeartbeatInterval
	origOpen := openForHashVerify
	uploadFinalizationLease = 120 * time.Millisecond
	uploadFinalizationHeartbeatInterval = 30 * time.Millisecond
	t.Cleanup(func() {
		uploadFinalizationLease = origLease
		uploadFinalizationHeartbeatInterval = origHB
		openForHashVerify = origOpen
	})

	payload := []byte("DELAYED-SHA256-VERIFICATION-DATA")
	sum := sha256.Sum256(payload)
	hashHex := hex.EncodeToString(sum[:])
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "slow.bin")
	require.NoError(t, os.WriteFile(tmpFile, payload, 0o644))

	openForHashVerify = func(ctx context.Context, _ driver.Handler, path string) (*os.File, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(360 * time.Millisecond):
		}
		return os.Open(path)
	}

	ctx := context.Background()
	logger := logging.NewConsoleLogger(logging.LevelError)
	cfg, err := conf.NewIniConfigProvider(filepath.Join(tmpDir, "conf.ini"), logger)
	require.NoError(t, err)
	kv := cache.NewMemoStore("", logger)
	m := &manager{kv: kv, l: logger, config: cfg, stateless: true}

	policy := &ent.StoragePolicy{
		ID:       1,
		Type:     types.PolicyTypeLocal,
		Settings: &types.PolicySetting{},
	}
	sess := fs.UploadSession{
		Policy:    policy,
		ChunkSize: int64(len(payload)),
		Props: &fs.UploadProps{
			UploadSessionID: "hb-session",
			Size:            int64(len(payload)),
			SavePath:        tmpFile,
			Hash:            hashHex,
			ExpireAt:        time.Now().Add(time.Hour),
		},
	}
	require.NoError(t, kv.Set(UploadSessionCachePrefix+sess.Props.UploadSessionID, sess, 3600))

	won, err := m.MarkChunkUploaded(ctx, &sess, 0)
	require.NoError(t, err)
	require.True(t, won)

	// Start slow CompleteUpload (> 3x lease duration).
	doneCh := make(chan error, 1)
	go func() {
		_, err := m.CompleteUpload(ctx, &sess)
		doneCh <- err
	}()

	// Wait past the initial un-renewed lease window; competing workers MUST NOT reclaim.
	time.Sleep(220 * time.Millisecond)
	competing := sess
	competing.FinalizingAt = time.Time{}
	reclaimedChunk, err := m.MarkChunkUploaded(ctx, &competing, 0)
	require.NoError(t, err)
	require.False(t, reclaimedChunk, "heartbeat must keep finalization lease alive during legitimate slow SHA-256 verification")

	// Also verify MarkRangeUploaded cannot reclaim an actively heartbeating session.
	raw, ok := kv.Get(UploadSessionCachePrefix + sess.Props.UploadSessionID)
	require.True(t, ok)
	rangeSess := raw.(fs.UploadSession)
	rangeSess.RangesReceived = [][2]int64{{0, int64(len(payload))}}
	require.NoError(t, kv.Set(UploadSessionCachePrefix+sess.Props.UploadSessionID, rangeSess, 3600))
	reclaimedRange, err := m.MarkRangeUploaded(ctx, &competing, 0, int64(len(payload)))
	require.NoError(t, err)
	require.False(t, reclaimedRange, "MarkRangeUploaded must not reclaim an actively heartbeating lease")

	require.NoError(t, <-doneCh)

	// Completed tombstone must remain in KV after successful completion.
	afterRaw, ok := kv.Get(UploadSessionCachePrefix + sess.Props.UploadSessionID)
	require.True(t, ok)
	require.True(t, afterRaw.(fs.UploadSession).Completed)
}

func TestCompleteUploadAbortsIfLeaseLostMidVerification(t *testing.T) {
	origLease := uploadFinalizationLease
	origHB := uploadFinalizationHeartbeatInterval
	origOpen := openForHashVerify
	uploadFinalizationLease = 5 * time.Second
	uploadFinalizationHeartbeatInterval = 0 // disable heartbeat to simulate stalled worker
	t.Cleanup(func() {
		uploadFinalizationLease = origLease
		uploadFinalizationHeartbeatInterval = origHB
		openForHashVerify = origOpen
	})

	payload := []byte("STALE-WORKER-CHECK")
	sum := sha256.Sum256(payload)
	hashHex := hex.EncodeToString(sum[:])
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "stale.bin")
	require.NoError(t, os.WriteFile(tmpFile, payload, 0o644))

	ctx := context.Background()
	logger := logging.NewConsoleLogger(logging.LevelError)
	cfg, err := conf.NewIniConfigProvider(filepath.Join(tmpDir, "conf.ini"), logger)
	require.NoError(t, err)
	kv := cache.NewMemoStore("", logger)
	var newerLeaseTime atomic.Value
	openForHashVerify = func(ctx context.Context, _ driver.Handler, path string) (*os.File, error) {
		// Simulate Worker B having reclaimed the lease with a newer FinalizingAt.
		raw, ok := kv.Get(UploadSessionCachePrefix + "lost-lease")
		if ok {
			cur := raw.(fs.UploadSession)
			ts := time.Now().Add(time.Second)
			cur.Finalizing = true
			cur.FinalizingAt = ts
			newerLeaseTime.Store(ts)
			_ = kv.Set(UploadSessionCachePrefix+"lost-lease", cur, 3600)
		}
		return os.Open(path)
	}
	m := &manager{kv: kv, l: logger, config: cfg}
	sess := fs.UploadSession{
		Policy: &ent.StoragePolicy{
			ID:       1,
			Type:     types.PolicyTypeLocal,
			Settings: &types.PolicySetting{},
		},
		ChunkSize: int64(len(payload)),
		Props: &fs.UploadProps{
			UploadSessionID: "lost-lease",
			Size:            int64(len(payload)),
			SavePath:        tmpFile,
			Hash:            hashHex,
			ExpireAt:        time.Now().Add(time.Hour),
		},
	}
	require.NoError(t, kv.Set(UploadSessionCachePrefix+"lost-lease", sess, 3600))
	won, err := m.MarkChunkUploaded(ctx, &sess, 0)
	require.NoError(t, err)
	require.True(t, won)

	_, err = m.CompleteUpload(ctx, &sess)
	require.Error(t, err)
	var lockErr serializer.AppError
	require.ErrorAs(t, err, &lockErr)
	require.Equal(t, serializer.CodeLockConflict, lockErr.Code)

	// Worker B's newer lease MUST remain intact.
	afterRaw, ok := kv.Get(UploadSessionCachePrefix + "lost-lease")
	require.True(t, ok)
	after := afterRaw.(fs.UploadSession)
	require.True(t, after.Finalizing)
	require.True(t, after.FinalizingAt.Equal(newerLeaseTime.Load().(time.Time)))
}

func TestCompletedTombstoneGuardsCancelFailAndLeaseTTL(t *testing.T) {
	ctx := context.Background()
	logger := logging.NewConsoleLogger(logging.LevelError)
	kv := cache.NewMemoStore("", logger)
	m := &manager{kv: kv, l: logger, stateless: true}

	// 1. CancelUploadSession & OnUploadFailed must no-op on Completed tombstone
	// without deleting the tombstone or touching storage.
	sess := fs.UploadSession{
		Completed: true,
		Props: &fs.UploadProps{
			UploadSessionID: "done-sess",
			SavePath:        "/nonexistent/should-never-delete.bin",
		},
	}
	require.NoError(t, kv.Set(UploadSessionCachePrefix+"done-sess", sess, 300))
	require.NoError(t, m.CancelUploadSession(ctx, nil, "done-sess"))
	m.OnUploadFailed(ctx, &sess)
	raw, ok := kv.Get(UploadSessionCachePrefix + "done-sess")
	require.True(t, ok, "Completed tombstone must not be removed by CancelUploadSession or OnUploadFailed")
	require.True(t, raw.(fs.UploadSession).Completed)

	// 2. finalizationSessionTTL must keep KV lease alive even past Props.ExpireAt.
	ttl := finalizationSessionTTL(time.Now().Add(-10*time.Second), true)
	require.GreaterOrEqual(t, ttl, int(uploadFinalizationLease.Seconds())+30)
}
