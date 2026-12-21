package workflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/ent/entity"
	"github.com/cloudreve/Cloudreve/v4/ent/storagepolicy"
	"github.com/cloudreve/Cloudreve/v4/ent/task"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/driver"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/queue"
)

type (
	// EntityHashVerifyTask streams local unencrypted version entities in bounded,
	// resumable batches to verify stored bytes against recorded SHA-256 hashes.
	// It never alters file contents and never overwrites mismatching hashes.
	EntityHashVerifyTask struct {
		*queue.DBTask
		state    *EntityHashVerifyState
		l        logging.Logger
		progress queue.Progresses
	}

	EntityHashMismatch struct {
		EntityID     int    `json:"entity_id"`
		PolicyID     int    `json:"policy_id"`
		Source       string `json:"source"`
		ExpectedHash string `json:"expected_hash"`
		ActualHash   string `json:"actual_hash,omitempty"`
		ExpectedSize int64  `json:"expected_size"`
		ActualSize   int64  `json:"actual_size,omitempty"`
		Reason       string `json:"reason"`
	}

	EntityHashVerifyState struct {
		// PolicyID optionally limits verification to one local storage policy.
		PolicyID int `json:"policy_id,omitempty"`
		// Cursor is the highest entity ID processed so far (ascending scan).
		Cursor int `json:"cursor,omitempty"`
		// BatchSize bounds entities read per task slice (default 25, max 100).
		BatchSize int `json:"batch_size,omitempty"`
		// PauseSeconds sleeps between slices via ResumeAfter to avoid I/O spikes.
		PauseSeconds int `json:"pause_seconds,omitempty"`
		// PauseMS optionally overrides PauseSeconds with millisecond precision (used by CLI).
		PauseMS int `json:"pause_ms,omitempty"`
		// MarkVerified enables setting EntityProps.HashVerified=true on exact
		// SHA-256 + size matches, and demoting HashVerified=false on reverification
		// mismatches. False runs in dry-run report-only mode.
		MarkVerified bool `json:"mark_verified,omitempty"`
		// Reverify also checks entities already marked HashVerified=true.
		Reverify bool `json:"reverify,omitempty"`

		Scanned       int                  `json:"scanned"`
		Skipped       int                  `json:"skipped"`
		Verified      int                  `json:"verified"`
		WouldVerify   int                  `json:"would_verify"`
		DemotedCount  int                  `json:"demoted_count"`
		WouldDemote   int                  `json:"would_demote"`
		MismatchCount int                  `json:"mismatch_count"`
		ErrorCount    int                  `json:"error_count"`
		Mismatches    []EntityHashMismatch `json:"mismatches,omitempty"`
		Truncated     bool                 `json:"truncated,omitempty"`
	}
)

const (
	HashVerifyDefaultBatchSize = 25
	HashVerifyMaxBatchSize     = 100
	HashVerifyMaxMismatchList  = 500
	ProgressTypeHashVerify     = "hash_verify"
)

func init() {
	queue.RegisterResumableTaskFactory(queue.EntityHashVerifyTaskType, NewEntityHashVerifyTaskFromModel)
}

// NewEntityHashVerifyTask creates a bounded, resumable verification task for
// existing local unencrypted entities. When markVerified is false it runs as a
// read-only dry run; mismatches are always reported and never rewritten.
func NewEntityHashVerifyTask(ctx context.Context, u *ent.User, policyID int, markVerified bool, batchSize int) (queue.Task, error) {
	if batchSize <= 0 {
		batchSize = HashVerifyDefaultBatchSize
	} else if batchSize > HashVerifyMaxBatchSize {
		batchSize = HashVerifyMaxBatchSize
	}
	state := &EntityHashVerifyState{
		PolicyID:     policyID,
		BatchSize:    batchSize,
		PauseSeconds: 1,
		MarkVerified: markVerified,
	}
	stateBytes, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal state: %w", err)
	}
	return &EntityHashVerifyTask{
		DBTask: &queue.DBTask{
			Task: &ent.Task{
				Type:          queue.EntityHashVerifyTaskType,
				CorrelationID: logging.CorrelationID(ctx),
				PrivateState:  string(stateBytes),
				PublicState:   &types.TaskPublicState{},
			},
			DirectOwner: u,
		},
	}, nil
}

func NewEntityHashVerifyTaskFromModel(t *ent.Task) queue.Task {
	return &EntityHashVerifyTask{
		DBTask: &queue.DBTask{
			Task: t,
		},
	}
}

func (m *EntityHashVerifyTask) Do(ctx context.Context) (task.Status, error) {
	dep := dependency.FromContext(ctx)
	m.l = dep.Logger()

	m.Lock()
	if m.progress == nil {
		m.progress = make(queue.Progresses)
	}
	m.progress[ProgressTypeHashVerify] = &queue.Progress{}
	m.Unlock()

	state := &EntityHashVerifyState{}
	if err := json.Unmarshal([]byte(m.State()), state); err != nil {
		return task.StatusError, fmt.Errorf("failed to unmarshal state: %s (%w)", err, queue.CriticalErr)
	}
	if state.BatchSize <= 0 {
		state.BatchSize = HashVerifyDefaultBatchSize
	} else if state.BatchSize > HashVerifyMaxBatchSize {
		state.BatchSize = HashVerifyMaxBatchSize
	}
	m.state = state

	next, err := m.runBatch(ctx, dep)

	newStateStr, marshalErr := json.Marshal(m.state)
	if marshalErr != nil {
		return task.StatusError, fmt.Errorf("failed to marshal state: %w", marshalErr)
	}
	m.Lock()
	m.Task.PrivateState = string(newStateStr)
	m.Unlock()
	return next, err
}

func (m *EntityHashVerifyTask) runBatch(ctx context.Context, dep dependency.Dep) (task.Status, error) {
	q := dep.DBClient().Entity.Query().
		Where(
			entity.IDGT(m.state.Cursor),
			entity.Type(int(types.EntityTypeVersion)),
			entity.ReferenceCountGT(0),
			entity.UploadSessionIDIsNil(),
			entity.HashNEQ(""),
		).
		Order(ent.Asc(entity.FieldID)).
		Limit(m.state.BatchSize)

	if m.state.PolicyID > 0 {
		q = q.Where(entity.StoragePolicyEntities(m.state.PolicyID))
	}

	entities, err := q.All(ctx)
	if err != nil {
		return task.StatusError, fmt.Errorf("failed to list entities for hash verification: %w", err)
	}
	if len(entities) == 0 {
		return task.StatusCompleted, nil
	}

	fm := manager.NewFileManager(dep, nil)
	defer fm.Recycle()

	policyCache := make(map[int]*ent.StoragePolicy)
	for _, e := range entities {
		if err := ctx.Err(); err != nil {
			m.ResumeAfter(0)
			return task.StatusSuspending, nil
		}

		if e.Props != nil && e.Props.EncryptMetadata != nil {
			m.state.Cursor = e.ID
			m.state.Scanned++
			atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
			m.state.Skipped++
			continue
		}
		if !m.state.Reverify && e.Props != nil && e.Props.HashVerified {
			m.state.Cursor = e.ID
			m.state.Scanned++
			atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
			m.state.Skipped++
			continue
		}

		policy, ok := policyCache[e.StoragePolicyEntities]
		if !ok {
			p, perr := dep.StoragePolicyClient().GetPolicyByID(ctx, e.StoragePolicyEntities)
			if perr != nil {
				if ctx.Err() != nil {
					m.ResumeAfter(0)
					return task.StatusSuspending, nil
				}
				m.state.Cursor = e.ID
				m.state.Scanned++
				atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
				m.recordIssue(EntityHashMismatch{
					EntityID:     e.ID,
					PolicyID:     e.StoragePolicyEntities,
					Source:       e.Source,
					ExpectedHash: strings.ToLower(e.Hash),
					ExpectedSize: e.Size,
					Reason:       fmt.Sprintf("failed to load policy: %v", perr),
				}, false)
				continue
			}
			policy = p
			policyCache[e.StoragePolicyEntities] = p
		}

		if policy.Type != types.PolicyTypeLocal || (policy.Settings != nil && policy.Settings.Encryption) || policy.Status == storagepolicy.StatusSuspended {
			m.state.Cursor = e.ID
			m.state.Scanned++
			atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
			m.state.Skipped++
			continue
		}

		d, err := fm.GetStorageDriver(ctx, policy)
		if err != nil {
			if ctx.Err() != nil {
				m.ResumeAfter(0)
				return task.StatusSuspending, nil
			}
			m.state.Cursor = e.ID
			m.state.Scanned++
			atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
			m.recordIssue(EntityHashMismatch{
				EntityID:     e.ID,
				PolicyID:     policy.ID,
				Source:       e.Source,
				ExpectedHash: strings.ToLower(e.Hash),
				ExpectedSize: e.Size,
				Reason:       fmt.Sprintf("failed to initialize storage driver: %v", err),
			}, false)
			continue
		}

		actualHash, actualSize, err := streamEntitySHA256(ctx, d, e.Source)
		if err != nil {
			if ctx.Err() != nil {
				m.ResumeAfter(0)
				return task.StatusSuspending, nil
			}
			m.state.Cursor = e.ID
			m.state.Scanned++
			atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
			m.recordIssue(EntityHashMismatch{
				EntityID:     e.ID,
				PolicyID:     policy.ID,
				Source:       e.Source,
				ExpectedHash: strings.ToLower(e.Hash),
				ExpectedSize: e.Size,
				Reason:       fmt.Sprintf("failed to read blob: %v", err),
			}, false)
			continue
		}

		expectedHash := strings.ToLower(e.Hash)
		wasVerified := e.Props != nil && e.Props.HashVerified
		if actualSize != e.Size || actualHash != expectedHash {
			reason := "hash_mismatch"
			if actualSize != e.Size {
				reason = "size_mismatch"
			}
			// If a previously verified entity fails reverification, demote it
			// from dedup eligibility in non-dry-run mode while strictly
			// preserving its bytes and historical hash.
			if wasVerified {
				if m.state.MarkVerified {
					updated, uerr := updateEntityHashVerifiedCAS(ctx, dep, e, false)
					if uerr != nil {
						if ctx.Err() != nil {
							m.ResumeAfter(0)
							return task.StatusSuspending, nil
						}
						m.state.Cursor = e.ID
						m.state.Scanned++
						atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
						m.recordIssue(EntityHashMismatch{
							EntityID:     e.ID,
							PolicyID:     policy.ID,
							Source:       e.Source,
							ExpectedHash: expectedHash,
							ActualHash:   actualHash,
							ExpectedSize: e.Size,
							ActualSize:   actualSize,
							Reason:       fmt.Sprintf("%s (failed to demote hash_verified: %v)", reason, uerr),
						}, true)
						continue
					}
					if updated {
						m.state.DemotedCount++
						reason += " (demoted)"
					} else {
						reason += " (concurrent_change)"
					}
				} else {
					m.state.WouldDemote++
				}
			}
			m.state.Cursor = e.ID
			m.state.Scanned++
			atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
			m.recordIssue(EntityHashMismatch{
				EntityID:     e.ID,
				PolicyID:     policy.ID,
				Source:       e.Source,
				ExpectedHash: expectedHash,
				ActualHash:   actualHash,
				ExpectedSize: e.Size,
				ActualSize:   actualSize,
				Reason:       reason,
			}, true)
			continue
		}

		if m.state.MarkVerified {
			if !wasVerified {
				updated, err := updateEntityHashVerifiedCAS(ctx, dep, e, true)
				if err != nil {
					if ctx.Err() != nil {
						m.ResumeAfter(0)
						return task.StatusSuspending, nil
					}
					m.state.Cursor = e.ID
					m.state.Scanned++
					atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
					m.recordIssue(EntityHashMismatch{
						EntityID:     e.ID,
						PolicyID:     policy.ID,
						Source:       e.Source,
						ExpectedHash: expectedHash,
						ActualHash:   actualHash,
						ExpectedSize: e.Size,
						ActualSize:   actualSize,
						Reason:       fmt.Sprintf("failed to persist hash_verified: %v", err),
					}, false)
					continue
				}
				if !updated {
					m.state.Cursor = e.ID
					m.state.Scanned++
					atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
					m.recordIssue(EntityHashMismatch{
						EntityID:     e.ID,
						PolicyID:     policy.ID,
						Source:       e.Source,
						ExpectedHash: expectedHash,
						ActualHash:   actualHash,
						ExpectedSize: e.Size,
						ActualSize:   actualSize,
						Reason:       "concurrent_change",
					}, false)
					continue
				}
			}
			m.state.Cursor = e.ID
			m.state.Scanned++
			atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
			m.state.Verified++
		} else {
			m.state.Cursor = e.ID
			m.state.Scanned++
			atomic.AddInt64(&m.progress[ProgressTypeHashVerify].Current, 1)
			m.state.WouldVerify++
		}
	}

	if len(entities) == m.state.BatchSize {
		pause := time.Duration(max(m.state.PauseSeconds, 0)) * time.Second
		if m.state.PauseMS > 0 {
			pause = time.Duration(m.state.PauseMS) * time.Millisecond
		}
		m.ResumeAfter(pause)
		return task.StatusSuspending, nil
	}
	return task.StatusCompleted, nil
}

// updateEntityHashVerifiedCAS updates EntityProps.HashVerified only if the row
// still matches the exact snapshot (hash, size, source, policy, completed)
// that was streamed and hashed, preventing stale updates after concurrent edits.
func updateEntityHashVerifiedCAS(ctx context.Context, dep dependency.Dep, e *ent.Entity, verified bool) (bool, error) {
	props := types.EntityProps{}
	if e.Props != nil {
		props = *e.Props
	}
	props.HashVerified = verified
	n, err := dep.DBClient().Entity.Update().
		Where(
			entity.ID(e.ID),
			entity.Hash(e.Hash),
			entity.Size(e.Size),
			entity.Source(e.Source),
			entity.StoragePolicyEntities(e.StoragePolicyEntities),
			entity.UploadSessionIDIsNil(),
		).
		SetProps(&props).
		Save(ctx)
	if err != nil {
		return false, err
	}
	if n > 0 {
		e.Props = &props
		return true, nil
	}
	return false, nil
}

func (m *EntityHashVerifyTask) recordIssue(issue EntityHashMismatch, isMismatch bool) {
	if isMismatch {
		m.state.MismatchCount++
		m.l.Warning("Entity hash verification mismatch for entity %d (%s): reason=%s expected=%s actual=%s size=%d/%d",
			issue.EntityID, issue.Source, issue.Reason, issue.ExpectedHash, issue.ActualHash, issue.ExpectedSize, issue.ActualSize)
	} else {
		m.state.ErrorCount++
		m.l.Warning("Entity hash verification error for entity %d (%s): %s", issue.EntityID, issue.Source, issue.Reason)
	}
	if len(m.state.Mismatches) < HashVerifyMaxMismatchList {
		m.state.Mismatches = append(m.state.Mismatches, issue)
	} else {
		m.state.Truncated = true
	}
}

type hashCtxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c hashCtxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func streamEntitySHA256(ctx context.Context, d driver.Handler, path string) (string, int64, error) {
	rc, err := d.Open(ctx, path)
	if err != nil {
		return "", 0, err
	}
	defer rc.Close()

	h := sha256.New()
	n, err := io.Copy(h, hashCtxReader{ctx: ctx, r: rc})
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func (m *EntityHashVerifyTask) Progress(ctx context.Context) queue.Progresses {
	m.Lock()
	defer m.Unlock()
	return m.progress
}

func (m *EntityHashVerifyTask) Summarize(hasher hashid.Encoder) *queue.Summary {
	if m.state == nil {
		if err := json.Unmarshal([]byte(m.State()), &m.state); err != nil {
			return nil
		}
	}
	return &queue.Summary{
		Props: map[string]any{
			"policy_id":      m.state.PolicyID,
			"cursor":         m.state.Cursor,
			"mark_verified":  m.state.MarkVerified,
			"scanned":        m.state.Scanned,
			"skipped":        m.state.Skipped,
			"verified":       m.state.Verified,
			"would_verify":   m.state.WouldVerify,
			"demoted_count":  m.state.DemotedCount,
			"would_demote":   m.state.WouldDemote,
			"mismatch_count": m.state.MismatchCount,
			"error_count":    m.state.ErrorCount,
			"truncated":      m.state.Truncated,
		},
	}
}
