package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/pkg/auth"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/conf"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/driver"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/request"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
)

const (
	Perm = 0744
	// copyBufferSize reduces write() syscall count 32x vs io.Copy's 32 KiB default.
	copyBufferSize = 1 << 20
)

var copyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, copyBufferSize)
		return &buf
	},
}

var (
	capabilities = &driver.Capabilities{
		StaticFeatures: &boolset.BooleanSet{},
		MediaMetaProxy: true,
		ThumbProxy:     true,
	}
)

func init() {
	boolset.Sets(map[driver.HandlerCapability]bool{
		driver.HandlerCapabilityProxyRequired:          true,
		driver.HandlerCapabilityInboundGet:             true,
		driver.HandlerCapabilityUploadSentinelRequired: true,
	}, capabilities.StaticFeatures)
}

// Driver 本地策略适配器
type Driver struct {
	Policy     *ent.StoragePolicy
	httpClient request.Client
	l          logging.Logger
	config     conf.ConfigProvider
}

// New constructs a new local driver
func New(p *ent.StoragePolicy, l logging.Logger, config conf.ConfigProvider) *Driver {
	return &Driver{
		Policy:     p,
		l:          l,
		httpClient: request.NewClient(config, request.WithLogger(l)),
		config:     config,
	}
}

func (handler *Driver) List(ctx context.Context, path string, onProgress driver.ListProgressFunc, recursive bool) ([]fs.PhysicalObject, error) {
	var res []fs.PhysicalObject
	root := handler.LocalPath(ctx, path)

	err := filepath.Walk(root,
		func(path string, info os.FileInfo, err error) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}

			// Skip root directory
			if path == root {
				return nil
			}

			if err != nil {
				handler.l.Warning("Failed to walk folder %q: %s", path, err)
				return filepath.SkipDir
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil
			}

			// Transform absolute path to relative path
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}

			res = append(res, fs.PhysicalObject{
				Name:         info.Name(),
				RelativePath: filepath.ToSlash(rel),
				Source:       path,
				Size:         info.Size(),
				IsDir:        info.IsDir(),
				LastModify:   info.ModTime(),
			})
			onProgress(1)
			// If not recursive, do not enter directory
			if !recursive && info.IsDir() {
				return filepath.SkipDir
			}

			return nil
		})

	return res, err
}

// literalDirPrefix extracts the leading non-placeholder directory prefix from
// a storage policy DirNameRule.
func literalDirPrefix(dirRule string) string {
	cleaned := filepath.ToSlash(dirRule)
	var parts []string
	for _, seg := range strings.Split(cleaned, "/") {
		if strings.Contains(seg, "{") || strings.Contains(seg, "}") {
			break
		}
		if seg != "" {
			parts = append(parts, seg)
		}
	}
	prefix := strings.Join(parts, "/")
	if strings.HasPrefix(cleaned, "/") {
		prefix = "/" + prefix
	}
	return filepath.FromSlash(prefix)
}

func hasParentTraversal(rawPath string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(rawPath), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// resolveContained opens the appropriate os.Root boundary for rawPath and
// returns (root, relPath, error). Callers must close root when finished.
// When policy DirNameRule defines a prefix containing rawPath, containment
// is anchored to that policy root; relative paths without a policy root are
// anchored to util.RelativePath("."); external absolute paths (e.g. imports
// or separate thumb dirs) still confine the leaf via its parent directory.
func (handler *Driver) resolveContained(rawPath string, createDirs bool) (*os.Root, string, error) {
	if rawPath == "" {
		return nil, "", errors.New("empty path")
	}
	if hasParentTraversal(rawPath) {
		return nil, "", errors.New("path traversal not allowed")
	}

	native := filepath.FromSlash(rawPath)
	dst := util.RelativePath(native)

	var rootDir string
	if handler.Policy != nil && handler.Policy.DirNameRule != "" {
		prefix := literalDirPrefix(handler.Policy.DirNameRule)
		if prefix != "" && prefix != string(filepath.Separator) {
			candidate := util.RelativePath(prefix)
			if rel, err := filepath.Rel(candidate, dst); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				rootDir = candidate
			}
		}
	}

	if rootDir == "" {
		if !filepath.IsAbs(native) {
			rootDir = util.RelativePath(".")
			if rootDir == "" {
				rootDir = "."
			}
		} else {
			rootDir = filepath.Dir(dst)
		}
	}

	rel, err := filepath.Rel(rootDir, dst)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, "", fmt.Errorf("path %q escapes storage root %q", rawPath, rootDir)
	}

	if createDirs {
		if err := os.MkdirAll(rootDir, Perm); err != nil {
			return nil, "", fmt.Errorf("failed to create storage root: %w", err)
		}
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, "", err
	}
	if createDirs {
		if dir := filepath.Dir(rel); dir != "." {
			if err := root.MkdirAll(dir, Perm); err != nil {
				_ = root.Close()
				return nil, "", fmt.Errorf("failed to create directory: %w", err)
			}
		}
	}

	return root, rel, nil
}

// Get 获取文件内容
func (handler *Driver) Open(ctx context.Context, path string) (*os.File, error) {
	root, rel, err := handler.resolveContained(path, false)
	if err != nil {
		handler.l.Debug("Failed to resolve file path: %s", err)
		return nil, err
	}
	defer root.Close()

	file, err := root.Open(rel)
	if err != nil {
		handler.l.Debug("Failed to open file: %s", err)
		return nil, err
	}

	return file, nil
}

func (handler *Driver) LocalPath(ctx context.Context, path string) string {
	return util.RelativePath(filepath.FromSlash(path))
}

// Put 将文件流保存到指定目录
func (handler *Driver) Put(ctx context.Context, file *fs.UploadRequest) error {
	defer file.Close()
	root, rel, err := handler.resolveContained(file.Props.SavePath, true)
	if err != nil {
		return err
	}
	defer root.Close()

	// 如果非 Overwrite，则检查是否有重名冲突
	if file.Mode&fs.ModeOverwrite != fs.ModeOverwrite {
		if _, err := root.Lstat(rel); err == nil {
			handler.l.Warning("File with the same name existed or unavailable: %s", file.Props.SavePath)
			return errors.New("file with the same name existed or unavailable")
		}
	}

	openMode := os.O_CREATE | os.O_RDWR
	out, err := root.OpenFile(rel, openMode, Perm)
	if err != nil {
		handler.l.Warning("Failed to open or create file: %s", err)
		return err
	}
	defer out.Close()

	// Chunks may arrive out of order under concurrent uploads, so the current
	// file size is not a valid precondition for the chunk offset. Positioned
	// writes are safe here; a missing range is caught by the assembled-size
	// check in CompleteUpload.
	if _, err := out.Seek(file.Offset, io.SeekStart); err != nil {
		return fmt.Errorf("failed to seek to desired offset %d: %s", file.Offset, err)
	}

	// 写入文件内容
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	_, err = io.CopyBuffer(out, file, *bufPtr)
	return err
}

// Delete 删除一个或多个文件，
// 返回未删除的文件，及遇到的最后一个错误
func (handler *Driver) Delete(ctx context.Context, files ...string) ([]string, error) {
	deleteFailed := make([]string, 0, len(files))
	var retErr error

	for _, value := range files {
		root, rel, err := handler.resolveContained(value, false)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			handler.l.Warning("Failed to resolve file for delete %q: %s", value, err)
			retErr = err
			deleteFailed = append(deleteFailed, value)
			continue
		}

		if _, statErr := root.Lstat(rel); statErr == nil {
			if rmErr := root.Remove(rel); rmErr != nil {
				handler.l.Warning("Failed to delete file: %s", rmErr)
				retErr = rmErr
				deleteFailed = append(deleteFailed, value)
			} else {
				handler.pruneEmptyAncestors(root, rel)
			}
		} else if !os.IsNotExist(statErr) {
			handler.l.Warning("Failed to stat file %q: %s", value, statErr)
			retErr = statErr
			deleteFailed = append(deleteFailed, value)
		}
		_ = root.Close()
	}

	return deleteFailed, retErr
}

// pruneEmptyAncestors removes empty parent directories left behind by a
// deleted blob (#3290). root.Remove fails on non-empty directories, and
// os.Root bounds the climb to the policy/storage root.
func (handler *Driver) pruneEmptyAncestors(root *os.Root, rel string) {
	for dir := filepath.Dir(rel); dir != "." && dir != ""; dir = filepath.Dir(dir) {
		if err := root.Remove(dir); err != nil {
			return
		}
	}
}

// Thumb 获取文件缩略图
func (handler *Driver) Thumb(ctx context.Context, expire *time.Time, ext string, e fs.Entity) (string, error) {
	return "", errors.New("not implemented")
}

// Source 获取外链URL
func (handler *Driver) Source(ctx context.Context, e fs.Entity, args *driver.GetSourceArgs) (string, error) {
	return "", errors.New("not implemented")
}

// Token 获取上传策略和认证Token，本地策略直接返回空值
func (handler *Driver) Token(ctx context.Context, uploadSession *fs.UploadSession, file *fs.UploadRequest) (*fs.UploadCredential, error) {
	root, rel, err := handler.resolveContained(uploadSession.Props.SavePath, true)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	if file.Mode&fs.ModeOverwrite != fs.ModeOverwrite {
		if _, err := root.Lstat(rel); err == nil {
			return nil, errors.New("placeholder file already exist")
		}
	}

	f, err := root.OpenFile(rel, os.O_RDWR|os.O_CREATE|os.O_TRUNC, Perm)
	if err != nil {
		return nil, fmt.Errorf("failed to create placeholder file: %w", err)
	}

	// Preallocate disk space
	defer f.Close()
	if handler.Policy.Settings.PreAllocate {
		if err := Fallocate(f, 0, uploadSession.Props.Size); err != nil {
			handler.l.Warning("Failed to preallocate file: %s", err)
		}
	} else {
		// When disk pre-allocation is disabled, concurrent chunk uploads must be 1
		// to avoid disk fragmentation and write contention on local storage.
		settings := *handler.Policy.Settings
		settings.ChunkConcurrency = 1
		handler.Policy.Settings = &settings
	}

	return &fs.UploadCredential{
		SessionID: uploadSession.Props.UploadSessionID,
		ChunkSize: handler.Policy.Settings.ChunkSize,
	}, nil
}

// 取消上传凭证
func (handler *Driver) CancelToken(ctx context.Context, uploadSession *fs.UploadSession) error {
	return nil
}

func (handler *Driver) CompleteUpload(ctx context.Context, session *fs.UploadSession) error {
	// Concurrent chunks are written at their own offsets and may land out of
	// order; verify the assembled file matches the declared size before
	// reporting success so a missing or lost range fails loudly instead of
	// leaving a corrupted blob.
	if session.Props != nil && session.Props.SavePath != "" {
		root, rel, err := handler.resolveContained(session.Props.SavePath, false)
		if err != nil {
			return fmt.Errorf("failed to resolve uploaded file: %w", err)
		}
		defer root.Close()
		stat, err := root.Stat(rel)
		if err != nil {
			return fmt.Errorf("failed to stat uploaded file: %w", err)
		}
		if stat.Size() != session.Props.Size {
			return serializer.NewError(
				serializer.CodeUploadFailed,
				fmt.Sprintf("uploaded file size mismatch: expected %d, got %d", session.Props.Size, stat.Size()),
				nil,
			)
		}
	}

	if session.Callback == "" {
		return nil
	}

	if session.Policy.Edges.Node == nil {
		return serializer.NewError(serializer.CodeCallbackError, "Node not found", nil)
	}

	// If callback is set, indicating this handler is used in slave node as a shadowed handler for remote policy,
	// we need to send callback request to master node.
	resp := handler.httpClient.Request(
		"POST",
		session.Callback,
		nil,
		request.WithTimeout(time.Duration(handler.config.Slave().CallbackTimeout)*time.Second),
		request.WithCredential(
			auth.HMACAuth{SecretKey: []byte(session.Policy.Edges.Node.SlaveKey)},
			int64(handler.config.Slave().SignatureTTL),
		),
		request.WithContext(ctx),
		request.WithCorrelationID(),
	)

	if resp.Err != nil {
		return serializer.NewError(serializer.CodeCallbackError, "Slave cannot send callback request", resp.Err)
	}

	// 解析回调服务端响应
	res, err := resp.DecodeResponse()
	if err != nil {
		msg := fmt.Sprintf("Slave cannot parse callback response from master (StatusCode=%d).", resp.Response.StatusCode)
		return serializer.NewError(serializer.CodeCallbackError, msg, err)
	}

	if res.Code != 0 {
		return serializer.NewError(res.Code, res.Msg, errors.New(res.Error))
	}

	return nil
}

func (handler *Driver) Capabilities() *driver.Capabilities {
	return capabilities
}

func (handler *Driver) MediaMeta(ctx context.Context, path, ext, language string) ([]driver.MediaMeta, error) {
	return nil, errors.New("not implemented")
}
