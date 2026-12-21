package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/task"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/cluster"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/driver"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs/dbfs"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/queue"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/gofrs/uuid"
	"github.com/samber/lo"
)

type (
	UploadManagement interface {
		// CreateUploadSession creates a upload session for given upload request
		CreateUploadSession(ctx context.Context, req *fs.UploadRequest, opts ...fs.Option) (*fs.UploadCredential, error)
		// ConfirmUploadSession confirms whether upload session is valid for upload.
		ConfirmUploadSession(ctx context.Context, session *fs.UploadSession, chunkIndex int) (fs.File, error)
		// Upload uploads file data to storage
		Upload(ctx context.Context, req *fs.UploadRequest, policy *ent.StoragePolicy, session *fs.UploadSession) error
		// CompleteUpload completes upload session and returns file object
		CompleteUpload(ctx context.Context, session *fs.UploadSession) (fs.File, error)
		// CancelUploadSession cancels upload session
		CancelUploadSession(ctx context.Context, path *fs.URI, sessionID string) error
		// OnUploadFailed should be called when an unmanaged upload failed before complete.
		OnUploadFailed(ctx context.Context, session *fs.UploadSession)
		// Similar to CompleteUpload, but does not create actual uplaod session in storage.
		PrepareUpload(ctx context.Context, req *fs.UploadRequest, opts ...fs.Option) (*fs.UploadSession, error)
		// PreValidateUpload pre-validates an upload request.
		PreValidateUpload(ctx context.Context, dst *fs.URI, files ...fs.PreValidateFile) error
		// MarkChunkUploaded atomically records the given chunk index as received on the
		// shared upload session and reports whether every chunk of the file has been
		// received. Callers must invoke CompleteUpload only when allReceived is true.
		// It is used to avoid triggering CompleteUpload prematurely when the client
		// uploads chunks concurrently and the last-indexed chunk arrives before some
		// earlier chunks are still in flight.
		MarkChunkUploaded(ctx context.Context, session *fs.UploadSession, chunkIndex int) (allReceived bool, err error)
		// MarkRangeUploaded atomically records the given byte range [offset, offset+length)
		// as received on the shared upload session and reports whether the whole file
		// is covered. Callers must invoke CompleteUpload only when allReceived is true.
		// It is used for arbitrary-range uploads (e.g. WebDAV Content-Range PUTs) where
		// chunks are addressed by byte offset rather than a fixed chunk index.
		MarkRangeUploaded(ctx context.Context, session *fs.UploadSession, offset, length int64) (allReceived bool, err error)
	}
)

// uploadSessionLocks holds per-session mutexes used to serialize chunk-progress
// bookkeeping. Entries are removed on every terminal path (CompleteUpload,
// CancelUploadSession, OnUploadFailed) to keep the map bounded to the number of
// in-flight upload sessions on this process.
var uploadSessionLocks sync.Map // map[string]*sync.Mutex

// uploadFinalizationLease bounds how long a single worker may hold the
// Finalizing claim before another retry may safely reclaim CompleteUpload
// (for example after a crash or server restart that persisted Finalizing=true).
var (
	uploadFinalizationLease             = 2 * time.Minute
	uploadFinalizationHeartbeatInterval = 40 * time.Second
	uploadCompletedTombstoneTTL         = 5 * time.Minute
)

func finalizationSessionTTL(expireAt time.Time, finalizing bool) int {
	ttl := max(1, int(time.Until(expireAt).Seconds()))
	if finalizing {
		// Ensure the KV lease never expires mid-verification even if a large
		// upload crosses its original Props.ExpireAt before the next heartbeat.
		minLeaseTTL := max(1, int(uploadFinalizationLease.Seconds())+30)
		if ttl < minLeaseTTL {
			ttl = minLeaseTTL
		}
	}
	return ttl
}

// CanClaimUploadFinalization reports whether a caller may safely claim or
// reclaim the Finalizing lease for s at time now.
func CanClaimUploadFinalization(s *fs.UploadSession, now time.Time) bool {
	if !s.Finalizing {
		return true
	}
	if s.FinalizingAt.IsZero() {
		return true
	}
	return now.Sub(s.FinalizingAt) >= uploadFinalizationLease
}

func canClaimUploadFinalization(s *fs.UploadSession, now time.Time) bool {
	return CanClaimUploadFinalization(s, now)
}

func lockUploadSession(sessionID string) *sync.Mutex {
	mu, _ := uploadSessionLocks.LoadOrStore(sessionID, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

func releaseUploadSessionLock(sessionID string) {
	uploadSessionLocks.Delete(sessionID)
}

// expectedChunkCount returns the total number of chunks the client is expected
// to upload for the given session. An empty file still produces a single
// zero-byte chunk on the client side (see assets/.../utils/helper.ts::getChunks
// which falls back to `file.slice(0)` when no chunks are produced).
func expectedChunkCount(s *fs.UploadSession) int {
	if s == nil || s.Props == nil {
		return 1
	}
	if s.ChunkSize <= 0 || s.Props.Size == 0 {
		return 1
	}
	return int((s.Props.Size + s.ChunkSize - 1) / s.ChunkSize)
}

func (m *manager) PreValidateUpload(ctx context.Context, dst *fs.URI, files ...fs.PreValidateFile) error {
	return m.fs.PreValidateUpload(ctx, dst, files...)
}

func (m *manager) CreateUploadSession(ctx context.Context, req *fs.UploadRequest, opts ...fs.Option) (*fs.UploadCredential, error) {
	o := newOption()
	for _, opt := range opts {
		opt.Apply(o)
	}

	// Validate metadata
	if req.Props.Metadata != nil {
		if _, err := m.validateMetadata(ctx, lo.MapToSlice(req.Props.Metadata, func(key string, value string) fs.MetadataPatch {
			return fs.MetadataPatch{
				Key:   key,
				Value: value,
			}
		})...); err != nil {
			return nil, err
		}
	}

	uploadSession := o.UploadSession
	var (
		err error
	)

	if uploadSession == nil {
		// If upload session not specified, invoke DBFS to create one
		sessionID := uuid.Must(uuid.NewV4()).String()
		req.Props.UploadSessionID = sessionID
		ttl := m.settings.UploadSessionTTL(ctx)
		req.Props.ExpireAt = time.Now().Add(ttl)

		// Prepare for upload
		uploadSession, err = m.fs.PrepareUpload(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("faield to prepare uplaod: %w", err)
		}
	}

	// Sessions injected externally (slave RPC path, stateless uploads) skip
	// PrepareUpload, so their required fields are validated here — a
	// malformed payload must return an error rather than panic below.
	if uploadSession.Props == nil || uploadSession.Props.Uri == nil ||
		uploadSession.Policy == nil || uploadSession.Policy.Settings == nil {
		return nil, serializer.NewError(serializer.CodeParamErr,
			"invalid upload session: missing props, uri, policy or policy settings", nil)
	}

	if uploadSession.Props.RapidUploaded {
		// File was materialized from an existing identical entity — no
		// storage credential or session cache is needed. Still queue the
		// same post-upload processing (media meta, full-text index) a
		// completed upload would get, since those are per-file.
		if !m.stateless {
			m.postProcessRapidUpload(ctx, uploadSession)
		}
		return &fs.UploadCredential{
			Uri:           uploadSession.Props.Uri.String(),
			StoragePolicy: uploadSession.Policy,
			Expires:       req.Props.ExpireAt.Unix(),
			RapidUploaded: true,
		}, nil
	}

	d, err := m.GetStorageDriver(ctx, m.CastStoragePolicyOnSlave(ctx, uploadSession.Policy))
	if err != nil {
		m.OnUploadFailed(ctx, uploadSession)
		return nil, err
	}

	uploadSession.ChunkSize = uploadSession.Policy.Settings.ChunkSize
	// Create upload credential for underlying storage driver
	credential := &fs.UploadCredential{}
	unrelayed := !uploadSession.Policy.Settings.Relay || m.stateless
	if unrelayed {
		credential, err = d.Token(ctx, uploadSession, req)
		if err != nil {
			m.OnUploadFailed(ctx, uploadSession)
			return nil, err
		}
	} else {
		// For relayed upload, we don't need to create credential
		uploadSession.ChunkSize = 0
		credential.ChunkSize = 0
		credential.EncryptMetadata = nil
		uploadSession.Props.ClientSideEncrypted = false
	}
	credential.SessionID = uploadSession.Props.UploadSessionID
	credential.Expires = req.Props.ExpireAt.Unix()
	credential.StoragePolicy = uploadSession.Policy
	credential.CallbackSecret = uploadSession.CallbackSecret
	credential.Uri = uploadSession.Props.Uri.String()
	credential.EncryptMetadata = uploadSession.EncryptMetadata
	if !unrelayed {
		credential.EncryptMetadata = nil
	}

	// If upload sentinel check is required, queue a check task
	if m.dep != nil && d.Capabilities().StaticFeatures.Enabled(int(driver.HandlerCapabilityUploadSentinelRequired)) {
		t, err := newUploadSentinelCheckTask(ctx, uploadSession)
		if err != nil {
			m.OnUploadFailed(ctx, uploadSession)
			return nil, fmt.Errorf("failed to create upload sentinel check task: %w", err)
		}

		if err := m.dep.EntityRecycleQueue(ctx).QueueTask(ctx, t); err != nil {
			m.OnUploadFailed(ctx, uploadSession)
			return nil, fmt.Errorf("failed to queue upload sentinel check task: %w", err)
		}

		uploadSession.SentinelTaskID = t.ID()
	}

	err = m.kv.Set(
		UploadSessionCachePrefix+req.Props.UploadSessionID,
		*uploadSession,
		max(1, int(req.Props.ExpireAt.Sub(time.Now()).Seconds())),
	)
	if err != nil {
		m.OnUploadFailed(ctx, uploadSession)
		return nil, err
	}

	return credential, nil
}

// postProcessRapidUpload resolves the linked entity's real storage policy
// driver (it may differ from the file's upload policy when dedup matched a
// cross-policy entity) and queues media-meta / full-text tasks with bounded
// retry on transient errors.
func (m *manager) postProcessRapidUpload(ctx context.Context, session *fs.UploadSession) {
	var (
		file fs.File
		err  error
	)
	for attempt := 0; attempt < 3; attempt++ {
		file, err = m.fs.Get(ctx, session.Props.Uri, dbfs.WithFileEntities())
		if err == nil || !inventory.IsTransientDBError(err) || attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			m.l.Error("Aborted rapid-upload post-processing for %q: %s", session.Props.Uri, ctx.Err())
			return
		case <-time.After(time.Duration(attempt+1) * 50 * time.Millisecond):
		}
	}
	if err != nil {
		m.l.Error("Failed to load rapid-uploaded file %q for post-processing (file committed, media-meta/index may require rebuild): %s", session.Props.Uri, err)
		return
	}
	entity, found := lo.Find(file.Entities(), func(e fs.Entity) bool {
		return e.ID() == session.EntityID
	})
	if !found {
		m.l.Warning("Rapid-uploaded file %d missing entity %d", session.FileID, session.EntityID)
		return
	}
	_, d, err := m.getEntityPolicyDriver(ctx, entity, nil)
	if err != nil {
		m.l.Error("Failed to resolve rapid-upload entity driver for file %d (entity %d): %s", session.FileID, session.EntityID, err)
		return
	}
	m.onNewEntityUploaded(ctx, session, d, file.OwnerID())
}

func (m *manager) ConfirmUploadSession(ctx context.Context, session *fs.UploadSession, chunkIndex int) (fs.File, error) {
	// Get placeholder file
	file, err := m.fs.Get(ctx, session.Props.Uri)
	if err != nil {
		return nil, fmt.Errorf("failed to get placeholder file: %w", err)
	}

	// Confirm locks on placeholder file
	if session.LockToken != "" {
		release, ls, err := m.fs.ConfirmLock(ctx, file, file.Uri(false), session.LockToken)
		if err != nil {
			return nil, fs.ErrLockExpired.WithError(err)
		}

		defer release()
		ctx = fs.LockSessionToContext(ctx, ls)
	}

	// Make sure this storage policy is OK to receive data from clients to Cloudreve server.
	if session.Policy.Type != types.PolicyTypeLocal && !session.Policy.Settings.Relay {
		return nil, serializer.NewError(serializer.CodePolicyNotAllowed, "", nil)
	}

	if chunkIndex < 0 {
		return nil, serializer.NewError(serializer.CodeInvalidChunkIndex, "Chunk index cannot be negative", nil)
	}

	actualSizeStart := int64(chunkIndex) * session.ChunkSize
	if session.Policy.Settings.ChunkSize == 0 && chunkIndex > 0 {
		return nil, serializer.NewError(serializer.CodeInvalidChunkIndex, "Chunk index cannot be greater than 0", nil)
	}

	if actualSizeStart > 0 && actualSizeStart >= session.Props.Size {
		return nil, serializer.NewError(serializer.CodeInvalidChunkIndex, "Chunk offset cannot be greater than file size", nil)
	}

	return file, nil
}

func (m *manager) PrepareUpload(ctx context.Context, req *fs.UploadRequest, opts ...fs.Option) (*fs.UploadSession, error) {
	return m.fs.PrepareUpload(ctx, req, opts...)
}

func (m *manager) Upload(ctx context.Context, req *fs.UploadRequest, policy *ent.StoragePolicy, session *fs.UploadSession) error {
	d, err := m.GetStorageDriver(ctx, m.CastStoragePolicyOnSlave(ctx, policy))
	if err != nil {
		return err
	}

	if session != nil && session.EncryptMetadata != nil && !req.Props.ClientSideEncrypted {
		cryptor, err := m.dep.EncryptorFactory(ctx)(session.EncryptMetadata.Algorithm)
		if err != nil {
			return fmt.Errorf("failed to create cryptor: %w", err)
		}

		err = cryptor.LoadMetadata(ctx, session.EncryptMetadata)
		if err != nil {
			return fmt.Errorf("failed to load encrypt metadata: %w", err)
		}

		if err := cryptor.SetSource(req.File, req.Seeker, req.Props.Size, 0); err != nil {
			return fmt.Errorf("failed to set source: %w", err)
		}

		req.File = cryptor

		if req.Seeker != nil {
			req.Seeker = cryptor
		}
	}

	if err := d.Put(ctx, req); err != nil {
		return serializer.NewError(serializer.CodeIOFailed, "Failed to upload file", err)
	}

	return nil
}

func (m *manager) MarkChunkUploaded(ctx context.Context, session *fs.UploadSession, chunkIndex int) (bool, error) {
	if session == nil || session.Props == nil {
		return false, fmt.Errorf("invalid upload session")
	}

	sessionID := session.Props.UploadSessionID
	mu := lockUploadSession(sessionID)
	mu.Lock()
	defer mu.Unlock()

	// Reload the session from KV so we observe progress recorded by concurrent
	// chunk uploads for the same session. On slave nodes m.kv is the in-process
	// MemoStore, on master it is either MemoStore or RedisStore; both are read
	// through the same interface here.
	raw, ok := m.kv.Get(UploadSessionCachePrefix + sessionID)
	if !ok {
		// Session already completed or cancelled elsewhere. Nothing to do —
		// the caller must not trigger CompleteUpload again.
		return false, nil
	}
	fresh, ok := raw.(fs.UploadSession)
	if !ok {
		return false, fmt.Errorf("unexpected upload session type in KV")
	}
	if fresh.ChunksReceived == nil {
		fresh.ChunksReceived = make(map[int]struct{})
	}

	total := expectedChunkCount(&fresh)
	if fresh.Completed {
		return false, nil
	}
	if fresh.Canceling {
		return false, fs.ErrLockConflict.WithError(fmt.Errorf("upload session is being cancelled"))
	}

	// Idempotent add: recording the same chunk index twice is a no-op.
	fresh.ChunksReceived[chunkIndex] = struct{}{}
	allReceived := len(fresh.ChunksReceived) >= total
	now := time.Now()
	claimFinalization := allReceived && canClaimUploadFinalization(&fresh, now)
	if claimFinalization {
		fresh.Finalizing = true
		fresh.FinalizingAt = now
	}

	// Persist the updated tracker unconditionally so retries, subsequent
	// chunks, and completion state survive across requests.
	ttl := finalizationSessionTTL(fresh.Props.ExpireAt, fresh.Finalizing)
	if err := m.kv.Set(UploadSessionCachePrefix+sessionID, fresh, ttl); err != nil {
		return false, fmt.Errorf("failed to persist upload session progress: %w", err)
	}

	// Trigger CompleteUpload when all chunks are received and no other worker
	// holds an unexpired finalization lease.
	if claimFinalization {
		session.ChunksReceived = fresh.ChunksReceived
		session.Finalizing = true
		session.FinalizingAt = now
		return true, nil
	}
	return false, nil
}

// mergeByteRanges inserts [start,end) into the sorted interval list and
// coalesces overlapping or adjacent intervals.
func mergeByteRanges(ranges [][2]int64, start, end int64) [][2]int64 {
	res := make([][2]int64, 0, len(ranges)+1)
	inserted := false
	for _, r := range ranges {
		if r[1] < start {
			res = append(res, r)
			continue
		}
		if r[0] > end {
			if !inserted {
				res = append(res, [2]int64{start, end})
				inserted = true
			}
			res = append(res, r)
			continue
		}
		// Overlapping or adjacent — extend the pending interval.
		if r[0] < start {
			start = r[0]
		}
		if r[1] > end {
			end = r[1]
		}
	}
	if !inserted {
		res = append(res, [2]int64{start, end})
	}
	return res
}

// rangesCoverFull reports whether merged intervals cover [0,total).
func rangesCoverFull(ranges [][2]int64, total int64) bool {
	return len(ranges) == 1 && ranges[0][0] <= 0 && ranges[0][1] >= total
}

func (m *manager) MarkRangeUploaded(ctx context.Context, session *fs.UploadSession, offset, length int64) (bool, error) {
	if session == nil || session.Props == nil || length < 0 || offset < 0 {
		return false, fmt.Errorf("invalid upload session or range")
	}

	sessionID := session.Props.UploadSessionID
	mu := lockUploadSession(sessionID)
	mu.Lock()
	defer mu.Unlock()

	raw, ok := m.kv.Get(UploadSessionCachePrefix + sessionID)
	if !ok {
		// Session already completed or cancelled elsewhere.
		return false, nil
	}
	fresh, ok := raw.(fs.UploadSession)
	if !ok {
		return false, fmt.Errorf("unexpected upload session type in KV")
	}

	if fresh.Completed {
		return false, nil
	}
	if fresh.Canceling {
		return false, fs.ErrLockConflict.WithError(fmt.Errorf("upload session is being cancelled"))
	}
	fresh.RangesReceived = mergeByteRanges(fresh.RangesReceived, offset, offset+length)
	allReceived := rangesCoverFull(fresh.RangesReceived, fresh.Props.Size)
	now := time.Now()
	claimFinalization := allReceived && canClaimUploadFinalization(&fresh, now)
	if claimFinalization {
		fresh.Finalizing = true
		fresh.FinalizingAt = now
	}

	ttl := finalizationSessionTTL(fresh.Props.ExpireAt, fresh.Finalizing)
	if err := m.kv.Set(UploadSessionCachePrefix+sessionID, fresh, ttl); err != nil {
		return false, fmt.Errorf("failed to persist upload session progress: %w", err)
	}

	if claimFinalization {
		session.RangesReceived = fresh.RangesReceived
		session.Finalizing = true
		session.FinalizingAt = now
		return true, nil
	}
	return false, nil
}

// releaseUploadFinalization clears Finalizing after a failed CompleteUpload so
// the next retry can safely re-attempt finalization while keeping received
// chunks/ranges intact.
func (m *manager) releaseUploadFinalization(session *fs.UploadSession) {
	if session == nil || session.Props == nil || m.kv == nil {
		return
	}
	sessionID := session.Props.UploadSessionID
	if sessionID == "" {
		return
	}
	mu := lockUploadSession(sessionID)
	mu.Lock()
	defer mu.Unlock()

	raw, ok := m.kv.Get(UploadSessionCachePrefix + sessionID)
	if !ok {
		return
	}
	fresh, ok := raw.(fs.UploadSession)
	if !ok || fresh.Completed || !fresh.Finalizing {
		return
	}
	// Only release the lease we actually hold; if another worker reclaimed a
	// stalled lease with a newer FinalizingAt, leave its claim intact.
	if !session.FinalizingAt.IsZero() && !fresh.FinalizingAt.Equal(session.FinalizingAt) {
		return
	}
	fresh.Finalizing = false
	fresh.FinalizingAt = time.Time{}
	ttl := max(1, int(time.Until(fresh.Props.ExpireAt).Seconds()))
	_ = m.kv.Set(UploadSessionCachePrefix+sessionID, fresh, ttl)
}

func (m *manager) renewUploadFinalization(session *fs.UploadSession) bool {
	if session == nil || session.Props == nil || m.kv == nil {
		return false
	}
	sessionID := session.Props.UploadSessionID
	if sessionID == "" {
		return false
	}
	mu := lockUploadSession(sessionID)
	mu.Lock()
	defer mu.Unlock()

	raw, ok := m.kv.Get(UploadSessionCachePrefix + sessionID)
	if !ok {
		return false
	}
	fresh, ok := raw.(fs.UploadSession)
	if !ok || fresh.Completed || !fresh.Finalizing {
		return false
	}
	if !session.FinalizingAt.IsZero() && !fresh.FinalizingAt.Equal(session.FinalizingAt) {
		return false
	}
	now := time.Now()
	if !now.After(fresh.FinalizingAt) {
		now = fresh.FinalizingAt.Add(time.Nanosecond)
	}
	fresh.FinalizingAt = now
	ttl := finalizationSessionTTL(fresh.Props.ExpireAt, true)
	if err := m.kv.Set(UploadSessionCachePrefix+sessionID, fresh, ttl); err != nil {
		return false
	}
	session.FinalizingAt = now
	return true
}

func (m *manager) ownsUploadFinalizationLease(session *fs.UploadSession) (owns bool, alreadyCompleted bool) {
	if session == nil || session.Props == nil || m.kv == nil || !session.Finalizing || session.FinalizingAt.IsZero() {
		return true, false
	}
	sessionID := session.Props.UploadSessionID
	if sessionID == "" {
		return true, false
	}
	mu := lockUploadSession(sessionID)
	mu.Lock()
	defer mu.Unlock()

	raw, ok := m.kv.Get(UploadSessionCachePrefix + sessionID)
	if !ok {
		return false, false
	}
	fresh, ok := raw.(fs.UploadSession)
	if !ok {
		return false, false
	}
	if fresh.Completed {
		return false, true
	}
	if !fresh.Finalizing {
		return false, false
	}
	return fresh.FinalizingAt.Equal(session.FinalizingAt), false
}

func (m *manager) startUploadFinalizationHeartbeat(ctx context.Context, session *fs.UploadSession) func() {
	if session == nil || session.Props == nil || m.kv == nil || !session.Finalizing || session.FinalizingAt.IsZero() {
		return func() {}
	}
	interval := uploadFinalizationHeartbeatInterval
	if interval <= 0 {
		return func() {}
	}
	// Snapshot the lease token for the heartbeat goroutine without racing the
	// caller's struct reads/writes; synchronize FinalizingAt updates via a mutex.
	var (
		hbMu     sync.Mutex
		hbSess   = *session
		done     = make(chan struct{})
		finished sync.WaitGroup
	)
	finished.Add(1)
	go func() {
		defer finished.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				hbMu.Lock()
				ok := m.renewUploadFinalization(&hbSess)
				hbMu.Unlock()
				if !ok {
					return
				}
			}
		}
	}()
	return func() {
		close(done)
		finished.Wait()
		hbMu.Lock()
		session.FinalizingAt = hbSess.FinalizingAt
		hbMu.Unlock()
	}
}

func (m *manager) markUploadCompleted(session *fs.UploadSession) {
	if session == nil || session.Props == nil || m.kv == nil {
		return
	}
	sessionID := session.Props.UploadSessionID
	if sessionID == "" {
		return
	}
	mu := lockUploadSession(sessionID)
	mu.Lock()
	defer mu.Unlock()

	// Retain a compact Completed tombstone briefly so retries arriving after a
	// lost HTTP response can confirm the committed upload instead of returning
	// CodeUploadSessionExpired.
	tombstone := *session
	tombstone.Completed = true
	tombstone.Finalizing = false
	tombstone.FinalizingAt = time.Time{}
	tombstone.ChunksReceived = nil
	tombstone.RangesReceived = nil
	ttl := max(1, int(uploadCompletedTombstoneTTL.Seconds()))
	if err := m.kv.Set(UploadSessionCachePrefix+sessionID, tombstone, ttl); err != nil {
		_ = m.kv.Delete(UploadSessionCachePrefix, sessionID)
	}
	releaseUploadSessionLock(sessionID)
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

var openForHashVerify = func(ctx context.Context, d driver.Handler, path string) (*os.File, error) {
	return d.Open(ctx, path)
}

// SetFinalizationTimingForTest overrides the finalization lease and heartbeat
// intervals for integration tests and returns a restore callback.
func SetFinalizationTimingForTest(lease, heartbeat time.Duration) func() {
	origLease, origHB := uploadFinalizationLease, uploadFinalizationHeartbeatInterval
	uploadFinalizationLease = lease
	uploadFinalizationHeartbeatInterval = heartbeat
	return func() {
		uploadFinalizationLease = origLease
		uploadFinalizationHeartbeatInterval = origHB
	}
}

// SetOpenForHashVerifyForTest overrides hash-verification file opening for
// integration tests and returns a restore callback.
func SetOpenForHashVerifyForTest(fn func(ctx context.Context, path string, open func() (*os.File, error)) (*os.File, error)) func() {
	orig := openForHashVerify
	openForHashVerify = func(ctx context.Context, d driver.Handler, path string) (*os.File, error) {
		return fn(ctx, path, func() (*os.File, error) { return d.Open(ctx, path) })
	}
	return func() {
		openForHashVerify = orig
	}
}

// verifyLocalEntityHash computes SHA-256 of the stored physical file on local
// unencrypted policies when a client supplied a hash, rejecting mismatches
// before completion and marking HashVerified=true only on an exact match.
func (m *manager) verifyLocalEntityHash(ctx context.Context, d driver.Handler, session *fs.UploadSession) error {
	if session == nil || session.Props == nil || session.Policy == nil {
		return nil
	}
	if session.Policy.Type != types.PolicyTypeLocal || session.EncryptMetadata != nil || session.Props.ClientSideEncrypted {
		return nil
	}
	expected := strings.ToLower(session.Props.Hash)
	if expected == "" {
		return nil
	}
	if session.Props.SavePath == "" {
		return serializer.NewError(serializer.CodeInternalSetting, "Missing stored path for hash verification", nil)
	}
	f, err := openForHashVerify(ctx, d, session.Props.SavePath)
	if err != nil {
		return serializer.NewError(serializer.CodeIOFailed, "Failed to open uploaded file for hash verification", err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx: ctx, r: f}); err != nil {
		return serializer.NewError(serializer.CodeIOFailed, "Failed to read uploaded file for hash verification", err)
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return serializer.NewError(serializer.CodeParamErr, fmt.Sprintf("Uploaded content hash mismatch (expected %s, got %s)", expected, actual), nil)
	}
	session.Props.HashVerified = true
	return nil
}

func (m *manager) claimCancelUploadSession(sessionID string) (*fs.UploadSession, bool, error) {
	mu := lockUploadSession(sessionID)
	mu.Lock()
	defer mu.Unlock()

	sessionRaw, ok := m.kv.Get(UploadSessionCachePrefix + sessionID)
	if !ok {
		return nil, false, nil
	}
	sessionTyped, ok := sessionRaw.(fs.UploadSession)
	if !ok {
		return nil, false, nil
	}
	// Never cancel, overwrite, or delete storage/tombstones for an upload
	// that already committed successfully.
	if sessionTyped.Completed {
		return &sessionTyped, true, nil
	}
	// Never cancel an upload while another worker holds an unexpired
	// finalization lease (e.g. during SHA-256 verification or DB commit).
	if sessionTyped.Finalizing && !CanClaimUploadFinalization(&sessionTyped, time.Now()) {
		return &sessionTyped, false, fs.ErrLockConflict.WithError(fmt.Errorf("cannot cancel upload while finalization is in progress"))
	}
	// Mark Canceling atomically so no concurrent chunk/range upload can claim
	// Finalizing while fs.CancelUploadSession / storage teardown runs.
	if !sessionTyped.Canceling {
		sessionTyped.Canceling = true
		ttl := finalizationSessionTTL(sessionTyped.Props.ExpireAt, true)
		if err := m.kv.Set(UploadSessionCachePrefix+sessionID, sessionTyped, ttl); err != nil {
			return &sessionTyped, false, fmt.Errorf("failed to persist canceling upload state: %w", err)
		}
	}
	return &sessionTyped, false, nil
}

func (m *manager) releaseCancelUploadSession(sessionID string) {
	mu := lockUploadSession(sessionID)
	mu.Lock()
	defer mu.Unlock()

	sessionRaw, ok := m.kv.Get(UploadSessionCachePrefix + sessionID)
	if !ok {
		return
	}
	sessionTyped, ok := sessionRaw.(fs.UploadSession)
	if !ok || sessionTyped.Completed || !sessionTyped.Canceling {
		return
	}
	sessionTyped.Canceling = false
	ttl := max(1, int(time.Until(sessionTyped.Props.ExpireAt).Seconds()))
	_ = m.kv.Set(UploadSessionCachePrefix+sessionID, sessionTyped, ttl)
}

func (m *manager) CancelUploadSession(ctx context.Context, path *fs.URI, sessionID string) error {
	// Atomically claim Canceling under the per-session lock so cancellation
	// cannot race an in-flight finalization or destroy a committed tombstone.
	session, completed, err := m.claimCancelUploadSession(sessionID)
	if err != nil {
		return err
	}
	if completed {
		return nil
	}

	var (
		staleEntities []fs.Entity
		indexDiff     *fs.IndexDiff
	)

	if !m.stateless {
		staleEntities, indexDiff, err = m.fs.CancelUploadSession(ctx, path, sessionID, session)
		if err != nil {
			if session != nil {
				m.releaseCancelUploadSession(sessionID)
			}
			return err
		}

		m.l.Debug("New stale entities: %v", staleEntities)
	}

	if session != nil {
		ctx = context.WithValue(ctx, cluster.SlaveNodeIDCtx{}, strconv.Itoa(session.Policy.NodeID))
		d, err := m.GetStorageDriver(ctx, m.CastStoragePolicyOnSlave(ctx, session.Policy))
		if err != nil {
			m.releaseCancelUploadSession(sessionID)
			return fmt.Errorf("failed to get storage driver: %w", err)
		}

		if m.stateless {
			if _, err = d.Delete(ctx, session.Props.SavePath); err != nil {
				m.releaseCancelUploadSession(sessionID)
				return fmt.Errorf("failed to delete file: %w", err)
			}
		} else {
			if err = d.CancelToken(ctx, session); err != nil {
				m.releaseCancelUploadSession(sessionID)
				return fmt.Errorf("failed to cancel upload session: %w", err)
			}
		}

		if session.SentinelTaskID > 0 && m.dep != nil {
			if err := m.dep.TaskClient().SetCompleteByID(ctx, session.SentinelTaskID); err != nil {
				m.l.Warning("Failed to set upload sentinel check task [%d] to complete: %s", session.SentinelTaskID, err)
			}
		}

		mu := lockUploadSession(session.Props.UploadSessionID)
		mu.Lock()
		if raw, ok := m.kv.Get(UploadSessionCachePrefix + session.Props.UploadSessionID); ok {
			if cur, ok := raw.(fs.UploadSession); ok {
				if cur.Completed {
					mu.Unlock()
					return nil
				}
				if cur.Finalizing && !CanClaimUploadFinalization(&cur, time.Now()) {
					mu.Unlock()
					return fs.ErrLockConflict.WithError(fmt.Errorf("upload finalization already in progress"))
				}
			}
		}
		m.kv.Delete(UploadSessionCachePrefix, session.Props.UploadSessionID)
		releaseUploadSessionLock(session.Props.UploadSessionID)
		mu.Unlock()
	}

	// Delete stale entities
	if len(staleEntities) > 0 {
		t, err := newExplicitEntityRecycleTask(ctx, lo.Map(staleEntities, func(entity fs.Entity, index int) int {
			return entity.ID()
		}))
		if err != nil {
			return fmt.Errorf("failed to create explicit entity recycle task: %w", err)
		}

		if err := m.dep.EntityRecycleQueue(ctx).QueueTask(ctx, t); err != nil {
			return fmt.Errorf("failed to queue explicit entity recycle task: %w", err)
		}
	}

	// Process index diff
	if indexDiff != nil {
		m.processIndexDiff(ctx, indexDiff)
	}

	return nil
}

func (m *manager) CompleteUpload(ctx context.Context, session *fs.UploadSession) (fs.File, error) {
	stopHB := m.startUploadFinalizationHeartbeat(ctx, session)
	hbStopped := false
	stopHeartbeat := func() {
		if !hbStopped {
			hbStopped = true
			stopHB()
		}
	}
	defer stopHeartbeat()

	d, err := m.GetStorageDriver(ctx, m.CastStoragePolicyOnSlave(ctx, session.Policy))
	if err != nil {
		stopHeartbeat()
		m.releaseUploadFinalization(session)
		return nil, err
	}

	if err := d.CompleteUpload(ctx, session); err != nil {
		stopHeartbeat()
		m.releaseUploadFinalization(session)
		return nil, err
	}

	if err := m.verifyLocalEntityHash(ctx, d, session); err != nil {
		stopHeartbeat()
		m.releaseUploadFinalization(session)
		return nil, err
	}

	// Ensure our heartbeat still owns the finalization lease before entering
	// the DB commit transaction; if a prolonged pause lost the lease to a
	// retrying worker, abort cleanly rather than racing CompleteUpload.
	// If another call already committed (Completed tombstone), proceed into
	// idempotent fs.CompleteUpload instead of returning ErrLockConflict.
	stopHeartbeat()
	if owns, alreadyCompleted := m.ownsUploadFinalizationLease(session); !owns && !alreadyCompleted {
		return nil, fs.ErrLockConflict.WithError(fmt.Errorf("upload finalization lease lost to another worker"))
	}

	var (
		file    fs.File
		ownerId int
	)
	if m.fs != nil {
		file, err = m.fs.CompleteUpload(ctx, session)
		if err != nil {
			m.releaseUploadFinalization(session)
			return nil, fmt.Errorf("failed to complete upload: %w", err)
		}

		ownerId = file.OwnerID()
	}

	if session.SentinelTaskID > 0 {
		// Cancel sentinel check task
		m.l.Debug("Cancel upload sentinel check task [%d].", session.SentinelTaskID)
		if err := m.dep.TaskClient().SetCompleteByID(ctx, session.SentinelTaskID); err != nil {
			m.l.Warning("Failed to set upload sentinel check task [%d] to complete: %s", session.SentinelTaskID, err)
		}
	}

	m.onNewEntityUploaded(ctx, session, d, ownerId)
	// Mark completed and remove upload session from KV.
	m.markUploadCompleted(session)
	return file, nil
}

func (m *manager) Update(ctx context.Context, req *fs.UploadRequest, opts ...fs.Option) (fs.File, error) {
	o := newOption()
	for _, opt := range opts {
		opt.Apply(o)
	}
	entityType := types.EntityTypeVersion
	if o.EntityType != nil {
		entityType = *o.EntityType
	}

	req.Props.EntityType = &entityType
	if o.EntityTypeNil {
		req.Props.EntityType = nil
	}

	req.Props.UploadSessionID = uuid.Must(uuid.NewV4()).String()
	// Sever side supported encryption algorithms
	req.Props.EncryptionSupported = []types.Cipher{types.CipherAES256CTR}

	if m.stateless {
		return m.updateStateless(ctx, req, o)
	}

	// Prepare for upload
	uploadSession, err := m.fs.PrepareUpload(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("faield to prepare uplaod: %w", err)
	}

	if err := m.Upload(ctx, req, uploadSession.Policy, uploadSession); err != nil {
		m.OnUploadFailed(ctx, uploadSession)
		return nil, fmt.Errorf("failed to upload new entity: %w", err)
	}

	file, err := m.CompleteUpload(ctx, uploadSession)
	if err != nil {
		m.OnUploadFailed(ctx, uploadSession)
		return nil, fmt.Errorf("failed to complete update: %w", err)
	}

	return file, nil
}

func (m *manager) OnUploadFailed(ctx context.Context, session *fs.UploadSession) {
	if session == nil || session.Completed {
		return
	}
	ctx = context.WithoutCancel(ctx)
	if session.Props != nil {
		defer releaseUploadSessionLock(session.Props.UploadSessionID)
		if m.kv != nil {
			_ = m.kv.Delete(UploadSessionCachePrefix, session.Props.UploadSessionID)
		}
	}
	if !m.stateless {
		if session.SentinelTaskID > 0 && m.dep != nil {
			if err := m.dep.TaskClient().SetCompleteByID(ctx, session.SentinelTaskID); err != nil {
				m.l.Warning("Failed to complete sentinel task [%d] on upload failure: %s", session.SentinelTaskID, err)
			}
		}
		if session.LockToken != "" {
			if err := m.Unlock(ctx, session.LockToken); err != nil {
				m.l.Warning("OnUploadFailed hook failed to unlock: %s", err)
			}
		}

		if session.Props != nil && session.NewFileCreated {
			if err := m.Delete(ctx, []*fs.URI{session.Props.Uri}, fs.WithSysSkipSoftDelete(true)); err != nil {
				m.l.Warning("OnUploadFailed hook failed to delete file: %s", err)
			}
		} else if !session.Importing && session.Props != nil {
			if _, err := m.fs.VersionControl(ctx, session.Props.Uri, session.EntityID, true); err != nil {
				m.l.Warning("OnUploadFailed hook failed to version control: %s", err)
			}
		}
	} else {
		if session.Props == nil {
			return
		}
		d, err := m.GetStorageDriver(ctx, m.CastStoragePolicyOnSlave(ctx, session.Policy))
		if err != nil {
			m.l.Warning("OnUploadFailed hook failed: %s", err)
			return
		}

		if failed, err := d.Delete(ctx, session.Props.SavePath); err != nil {
			m.l.Warning("OnUploadFailed hook failed to remove uploaded file: %s, failed file: %v", err, failed)
		}
	}
}

// similar to Update, but expected to be executed on slave node.
func (m *manager) updateStateless(ctx context.Context, req *fs.UploadRequest, o *fs.FsOption) (fs.File, error) {
	// Prepare for upload
	res, err := o.Node.PrepareUpload(ctx, &fs.StatelessPrepareUploadService{
		UploadRequest: req,
		UserID:        o.StatelessUserID,
	})
	if err != nil {
		return nil, fmt.Errorf("faield to prepare uplaod: %w", err)
	}
	// A successful upstream call may still return a response with nil Req or
	// Session, observed when the master returned 502 mid-prepare (#3441) and
	// crashed the slave on the next attribute access.
	if res == nil || res.Req == nil || res.Session == nil {
		return nil, fmt.Errorf("stateless prepare upload returned an incomplete response")
	}

	req.Props = res.Req.Props
	if err := m.Upload(ctx, req, res.Session.Policy, res.Session); err != nil {
		if err := o.Node.OnUploadFailed(ctx, &fs.StatelessOnUploadFailedService{
			UploadSession: res.Session,
			UserID:        o.StatelessUserID,
		}); err != nil {
			m.l.Warning("Failed to call stateless OnUploadFailed: %s", err)
		}
		return nil, fmt.Errorf("failed to upload new entity: %w", err)
	}

	err = o.Node.CompleteUpload(ctx, &fs.StatelessCompleteUploadService{
		UploadSession: res.Session,
		UserID:        o.StatelessUserID,
	})
	if err != nil {
		if err := o.Node.OnUploadFailed(ctx, &fs.StatelessOnUploadFailedService{
			UploadSession: res.Session,
			UserID:        o.StatelessUserID,
		}); err != nil {
			m.l.Warning("Failed to call stateless OnUploadFailed: %s", err)
		}
		return nil, fmt.Errorf("failed to complete update: %w", err)
	}

	return nil, nil
}

func (m *manager) onNewEntityUploaded(ctx context.Context, session *fs.UploadSession, d driver.Handler, owner int) {
	if !m.stateless {
		// Submit media meta task for new entity
		m.mediaMetaForNewEntity(ctx, session, d)
		// Submit full text index task for new entity
		m.fullTextIndexForNewEntity(ctx, session, owner)
	}
}

// Upload sentinel check task is used for compliant storage policy (COS, S3...), it will delete the marked entity.
// It is expected to be queued after upload session is created, and canceled after upload callback is completed.
// If this task is executed, it means the upload callback does not complete in time.
type (
	UploadSentinelCheckTask struct {
		*queue.DBTask
	}
	UploadSentinelCheckTaskState struct {
		Session *fs.UploadSession `json:"session"`
	}
)

const (
	uploadSentinelCheckMargin = 5 * time.Minute
)

func init() {
	queue.RegisterResumableTaskFactory(queue.UploadSentinelCheckTaskType, NewUploadSentinelCheckTaskFromModel)
}

func NewUploadSentinelCheckTaskFromModel(task *ent.Task) queue.Task {
	return &UploadSentinelCheckTask{
		DBTask: &queue.DBTask{
			Task: task,
		},
	}
}

func newUploadSentinelCheckTask(ctx context.Context, uploadSession *fs.UploadSession) (*ExplicitEntityRecycleTask, error) {
	state := &UploadSentinelCheckTaskState{
		Session: uploadSession,
	}
	stateBytes, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal state: %w", err)
	}

	resumeAfter := uploadSession.Props.ExpireAt.Add(uploadSentinelCheckMargin)
	t := &ExplicitEntityRecycleTask{
		DBTask: &queue.DBTask{
			Task: &ent.Task{
				Type:          queue.UploadSentinelCheckTaskType,
				CorrelationID: logging.CorrelationID(ctx),
				PrivateState:  string(stateBytes),
				PublicState: &types.TaskPublicState{
					ResumeTime: resumeAfter.Unix(),
				},
			},
			DirectOwner: inventory.UserFromContext(ctx),
		},
	}
	return t, nil
}

func (m *UploadSentinelCheckTask) Do(ctx context.Context) (task.Status, error) {
	dep := dependency.FromContext(ctx)
	taskClient := dep.TaskClient()
	l := dep.Logger()
	fm := NewFileManager(dep, inventory.UserFromContext(ctx)).(*manager)

	// Check if sentinel is canceled due to callback complete
	t, err := taskClient.GetTaskByID(ctx, m.ID())
	if err != nil {
		return task.StatusError, fmt.Errorf("failed to get task by ID: %w", err)
	}

	if t.Status == task.StatusCompleted {
		l.Info("Upload sentinel check task [%d] is canceled due to callback complete.", m.ID())
		return task.StatusCompleted, nil
	}

	// unmarshal state
	state := &UploadSentinelCheckTaskState{}
	if err := json.Unmarshal([]byte(m.State()), state); err != nil {
		return task.StatusError, fmt.Errorf("failed to unmarshal state: %w", err)
	}

	if state.Session == nil || state.Session.Props == nil ||
		state.Session.Props.Uri == nil || state.Session.Props.UploadSessionID == "" {
		l.Warning("Upload sentinel check [%d] skipped: incomplete session metadata.", m.ID())
		return task.StatusCompleted, nil
	}

	l.Info("Upload sentinel check triggered, clean up stale place holder entity [%d].", state.Session.EntityID)
	entity, err := fm.fs.GetEntity(ctx, state.Session.EntityID)
	if err != nil {
		if isMissingPlaceholderError(err) {
			l.Debug("Entity [%d] not found, skip sentinel check.", state.Session.EntityID)
			return task.StatusCompleted, nil
		}
		return task.StatusError, fmt.Errorf("failed to get entity [%d] for sentinel check: %w", state.Session.EntityID, err)
	}
	if entity.UploadSessionID() == nil {
		// Upload already completed and cleared its placeholder upload session ID.
		return task.StatusCompleted, nil
	}
	if entity.UploadSessionID().String() != state.Session.Props.UploadSessionID {
		// Entity no longer belongs to this upload session.
		return task.StatusCompleted, nil
	}

	cancelErr := fm.CancelUploadSession(ctx, state.Session.Props.Uri, state.Session.Props.UploadSessionID)
	if cancelErr == nil {
		return task.StatusCompleted, nil
	}

	// Re-check entity state before any destructive fallback so a racing
	// upload completion, lock conflict, or transient DB error can never delete
	// a live blob.
	refreshed, gerr := fm.fs.GetEntity(ctx, state.Session.EntityID)
	if gerr != nil {
		if isMissingPlaceholderError(gerr) {
			return task.StatusCompleted, nil
		}
		return task.StatusError, fmt.Errorf("sentinel cancel failed (%w) and entity re-check failed: %v", cancelErr, gerr)
	}
	if refreshed.UploadSessionID() == nil || refreshed.UploadSessionID().String() != state.Session.Props.UploadSessionID {
		l.Info("Upload sentinel check [%d] aborted: entity [%d] is no longer owned by session %q.", m.ID(), state.Session.EntityID, state.Session.Props.UploadSessionID)
		return task.StatusCompleted, nil
	}
	if inventory.IsTransientDBError(cancelErr) {
		return task.StatusError, fmt.Errorf("sentinel CancelUploadSession hit transient DB error: %w", cancelErr)
	}
	if !isMissingPlaceholderError(cancelErr) {
		return task.StatusError, fmt.Errorf("sentinel CancelUploadSession failed (refusing blob delete): %w", cancelErr)
	}
	l.Debug("Sentinel CancelUploadSession for entity [%d] reported missing placeholder (%s), falling back to blob delete.", state.Session.EntityID, cancelErr)

	_, d, err := fm.getEntityPolicyDriver(ctx, refreshed, nil)
	if err != nil {
		l.Debug("Failed to get storage driver for entity [%d]: %s", state.Session.EntityID, err)
		return task.StatusError, err
	}

	_, err = d.Delete(ctx, refreshed.Source())
	if err != nil {
		l.Debug("Failed to delete entity source [%d]: %s", state.Session.EntityID, err)
		return task.StatusError, err
	}

	if err := d.CancelToken(ctx, state.Session); err != nil {
		l.Debug("Failed to cancel token [%d]: %s", state.Session.EntityID, err)
	}

	return task.StatusCompleted, nil
}

// isMissingPlaceholderError reports whether CancelUploadSession failed because
// the placeholder file or upload session no longer exists in the database.
func isMissingPlaceholderError(err error) bool {
	if err == nil {
		return false
	}
	if ent.IsNotFound(err) || errors.Is(err, fs.ErrEntityNotExist) {
		return true
	}
	var ae *serializer.AggregateError
	if errors.As(err, &ae) {
		raw := ae.Raw()
		if len(raw) == 0 {
			return false
		}
		for _, sub := range raw {
			if !isMissingPlaceholderError(sub) {
				return false
			}
		}
		return true
	}
	var appErr serializer.AppError
	return errors.As(err, &appErr) && appErr.Code == serializer.CodeNotFound
}
