package explorer

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/inventory"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/cluster"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs/dbfs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/hashid"
	"github.com/cloudreve/Cloudreve/v4/pkg/request"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/gin-gonic/gin"
)

// CreateUploadSessionService 获取上传凭证服务
type (
	CreateUploadSessionParameterCtx struct{}
	CreateUploadSessionService      struct {
		Uri                 string            `json:"uri" binding:"required"`
		Size                int64             `json:"size" binding:"min=0"`
		// LastModified is the client's source modification timestamp in Unix
		// milliseconds. Pointer distinguishes omitted/null from epoch (0) and
		// negative pre-1970 values.
		LastModified        *int64            `json:"last_modified"`
		// SourceCreatedAt is the optional original source creation/birth
		// timestamp in Unix milliseconds, distinct from server created_at.
		SourceCreatedAt     *int64            `json:"source_created_at"`
		MimeType            string            `json:"mime_type"`
		PolicyID            string            `json:"policy_id"`
		Metadata            map[string]string `json:"metadata" binding:"max=256"`
		EntityType          string            `json:"entity_type" binding:"eq=|eq=live_photo|eq=version"`
		EncryptionSupported []types.Cipher    `json:"encryption_supported"`
		Previous            string            `json:"previous" form:"previous"`
		// Hash is the client-computed sha256 of the content, enabling
		// duplicate detection / instant upload when dedup is enabled.
		Hash string `json:"hash" binding:"omitempty,hexadecimal,len=64"`
	}
)

// Create 创建新的上传会话
func (service *CreateUploadSessionService) Create(c context.Context) (*UploadSessionResponse, error) {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uri, err := fs.NewUriFromString(service.Uri)
	if err != nil {
		return nil, serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	var entityType *types.EntityType
	switch service.EntityType {
	case "live_photo":
		livePhoto := types.EntityTypeLivePhoto
		entityType = &livePhoto
	case "version":
		version := types.EntityTypeVersion
		entityType = &version
	}

	hasher := dep.HashIDEncoder()
	policyId := 0
	if service.PolicyID != "" {
		policyId, err = hasher.Decode(service.PolicyID, hashid.PolicyID)
		if err != nil {
			return nil, serializer.NewError(serializer.CodeParamErr, "unknown policy id", err)
		}
	}

	uploadRequest := &fs.UploadRequest{
		Props: &fs.UploadProps{
			Uri:  uri,
			Size: service.Size,

			PreviousVersion:        service.Previous,
			MimeType:               service.MimeType,
			Metadata:               service.Metadata,
			EntityType:             entityType,
			PreferredStoragePolicy: policyId,
			EncryptionSupported:    service.EncryptionSupported,
			ClientSideEncrypted:    len(service.EncryptionSupported) > 0,
			Hash:                   strings.ToLower(service.Hash),
		},
	}

	if service.LastModified != nil {
		lastModified := time.UnixMilli(*service.LastModified).UTC()
		uploadRequest.Props.LastModified = &lastModified
		uploadRequest.Props.LastModifiedIsSource = true
	}
	if service.SourceCreatedAt != nil {
		sourceCreatedAt := time.UnixMilli(*service.SourceCreatedAt).UTC()
		uploadRequest.Props.SourceCreatedAt = &sourceCreatedAt
	}

	credential, err := m.CreateUploadSession(c, uploadRequest)
	if err != nil {
		return nil, err
	}

	return BuildUploadSessionResponse(credential, hasher), nil
}

type (
	UploadParameterCtx struct{}
	// UploadService 本机及从机策略上传服务
	UploadService struct {
		ID    string `uri:"sessionId" binding:"required"`
		Index int    `uri:"index" form:"index" binding:"min=0"`
	}
)

// LocalUpload 处理本机文件分片上传
func (service *UploadService) LocalUpload(c *gin.Context) error {
	dep := dependency.FromContext(c)
	kv := dep.KV()

	uploadSessionRaw, ok := kv.Get(manager.UploadSessionCachePrefix + service.ID)
	if !ok {
		return serializer.NewError(serializer.CodeUploadSessionExpired, "", nil)
	}

	uploadSession := uploadSessionRaw.(fs.UploadSession)

	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	if uploadSession.UID != user.ID {
		return serializer.NewError(serializer.CodeUploadSessionExpired, "", nil)
	}

	// Retry after a committed upload whose HTTP response was lost: verify the
	// file/entity is truly committed in DB and return success without touching
	// the committed blob on disk.
	if uploadSession.Completed {
		if uploadSession.Props == nil || uploadSession.Props.Uri == nil {
			return serializer.NewError(serializer.CodeUploadSessionExpired, "", nil)
		}
		file, err := m.Get(c, uploadSession.Props.Uri, dbfs.WithFileEntities())
		if err != nil {
			return serializer.NewError(serializer.CodeUploadSessionExpired, "", nil)
		}
		entityType := types.EntityTypeVersion
		if uploadSession.Props.EntityType != nil {
			entityType = *uploadSession.Props.EntityType
		}
		for _, e := range file.Entities() {
			if e.ID() == uploadSession.EntityID && e.UploadSessionID() == nil &&
				(entityType != types.EntityTypeVersion || file.PrimaryEntityID() == e.ID()) {
				return nil
			}
		}
		return serializer.NewError(serializer.CodeUploadSessionExpired, "", nil)
	}

	// Never overwrite/truncate bytes on disk while another worker holds an
	// unexpired finalization lease (e.g. during SHA-256 verification).
	if uploadSession.Finalizing && !manager.CanClaimUploadFinalization(&uploadSession, time.Now()) {
		return fs.ErrLockConflict.WithError(fmt.Errorf("upload finalization already in progress"))
	}

	// Confirm upload session and chunk index
	placeholder, err := m.ConfirmUploadSession(c, &uploadSession, service.Index)
	if err != nil {
		return err
	}

	return processChunkUpload(c, m, &uploadSession, service.Index, placeholder, fs.ModeOverwrite)
}

// SlaveUpload 处理从机文件分片上传
func (service *UploadService) SlaveUpload(c *gin.Context) error {
	dep := dependency.FromContext(c)
	kv := dep.KV()

	uploadSessionRaw, ok := kv.Get(manager.UploadSessionCachePrefix + service.ID)
	if !ok {
		return serializer.NewError(serializer.CodeUploadSessionExpired, "", nil)
	}

	uploadSession := uploadSessionRaw.(fs.UploadSession)
	if uploadSession.Completed {
		return nil
	}
	if uploadSession.Finalizing && !manager.CanClaimUploadFinalization(&uploadSession, time.Now()) {
		return fs.ErrLockConflict.WithError(fmt.Errorf("upload finalization already in progress"))
	}
	uploadSession.Props.ClientSideEncrypted = true

	// Parse and validate chunk index from query
	chunkIndex, err := strconv.Atoi(c.Query("chunk"))
	if err != nil || chunkIndex < 0 {
		return serializer.NewError(serializer.CodeInvalidChunkIndex, "Invalid chunk index", err)
	}
	if uploadSession.Policy != nil && uploadSession.Policy.Settings != nil &&
		uploadSession.Policy.Settings.ChunkSize == 0 && chunkIndex > 0 {
		return serializer.NewError(serializer.CodeInvalidChunkIndex, "Chunk index cannot be greater than 0", nil)
	}
	actualSizeStart := int64(chunkIndex) * uploadSession.ChunkSize
	if actualSizeStart > 0 && actualSizeStart >= uploadSession.Props.Size {
		return serializer.NewError(serializer.CodeInvalidChunkIndex, "Chunk offset cannot be greater than file size", nil)
	}
	service.Index = chunkIndex

	m := manager.NewFileManager(dep, nil)
	defer m.Recycle()

	return processChunkUpload(c, m, &uploadSession, service.Index, nil, fs.ModeOverwrite)
}

func processChunkUpload(c *gin.Context, m manager.FileManager, session *fs.UploadSession, index int, file fs.File, mode fs.WriteMode) error {
	// 取得并校验文件大小是否符合分片要求
	chunkSize := session.ChunkSize
	isLastChunk := session.ChunkSize == 0 || int64(index+1)*chunkSize >= session.Props.Size
	expectedLength := chunkSize
	if isLastChunk {
		expectedLength = session.Props.Size - int64(index)*chunkSize
	}

	rc, fileSize, err := request.SniffContentLength(c.Request)
	if err != nil || (expectedLength != fileSize) {
		return serializer.NewError(
			serializer.CodeInvalidContentLength,
			fmt.Sprintf("Invalid Content-Length (expected: %d)", expectedLength),
			err,
		)
	}

	// 非首个分片时需要允许覆盖
	if index > 0 {
		mode |= fs.ModeOverwrite
	}

	req := &fs.UploadRequest{
		File:   rc,
		Offset: chunkSize * int64(index),
		Props:  session.Props.Copy(),
		Mode:   mode,
	}

	// 执行上传
	ctx := context.WithValue(c, cluster.SlaveNodeIDCtx{}, strconv.Itoa(session.Policy.NodeID))
	err = m.Upload(ctx, req, session.Policy, session)
	if err != nil {
		return err
	}

	if rc, ok := req.File.(request.LimitReaderCloser); ok {
		if rc.Count() != expectedLength {
			err := fmt.Errorf("uploaded data(%d) does not match purposed size(%d)", rc.Count(), req.Props.Size)
			return serializer.NewError(serializer.CodeIOFailed, "Uploaded data does not match purposed size", err)
		}
	}

	// Finish upload only after every chunk has been received. When the client
	// uploads chunks concurrently the last-indexed chunk can arrive before some
	// earlier chunks; relying solely on isLastChunk would trigger CompleteUpload
	// prematurely and truncate later-arriving chunks.
	allReceived, err := m.MarkChunkUploaded(ctx, session, index)
	if err != nil {
		return err
	}
	if !allReceived {
		// A missing session record (expired TTL, eviction, or a racing
		// cancel) means completion can never trigger — fail loudly so the
		// client retries instead of leaving a permanently stuck placeholder.
		// Likewise, never report success while another worker still holds an
		// active Finalizing claim for this upload.
		dep := dependency.FromContext(c)
		raw, ok := dep.KV().Get(manager.UploadSessionCachePrefix + session.Props.UploadSessionID)
		if !ok {
			return serializer.NewError(serializer.CodeUploadSessionExpired, "", nil)
		}
		if fresh, ok := raw.(fs.UploadSession); ok {
			if fresh.Completed {
				return nil
			}
			if fresh.Finalizing {
				return fs.ErrLockConflict.WithError(fmt.Errorf("upload finalization already in progress"))
			}
		}
	}
	if allReceived {
		_, err := m.CompleteUpload(ctx, session)
		if err != nil {
			return fmt.Errorf("failed to complete upload: %w", err)
		}
	}

	return nil
}

type (
	DeleteUploadSessionParameterCtx struct{}
	DeleteUploadSessionService      struct {
		ID  string `json:"id" binding:"required"`
		Uri string `json:"uri" binding:"required"`
	}
)

// Delete deletes the specified upload session
func (service *DeleteUploadSessionService) Delete(c *gin.Context) error {
	dep := dependency.FromContext(c)
	user := inventory.UserFromContext(c)
	m := manager.NewFileManager(dep, user)
	defer m.Recycle()

	uri, err := fs.NewUriFromString(service.Uri)
	if err != nil {
		return serializer.NewError(serializer.CodeParamErr, "unknown uri", err)
	}

	return m.CancelUploadSession(c, uri, service.ID)
}
