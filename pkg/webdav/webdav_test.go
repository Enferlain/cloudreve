package webdav

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/boolset"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/request"
	"github.com/cloudreve/Cloudreve/v4/pkg/setting"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	"github.com/gin-gonic/gin"
)

type copyMoveOperationsStub struct {
	calls         []string
	deleteErr     error
	moveErr       error
	renameErr     error
	moveIsCopy    bool
	translateURI  *fs.URI
	translateErr  error
	translateHits int
}

func (s *copyMoveOperationsStub) Delete(context.Context, []*fs.URI, ...fs.Option) error {
	s.calls = append(s.calls, "delete")
	return s.deleteErr
}

func (s *copyMoveOperationsStub) MoveOrCopy(_ context.Context, _ []*fs.URI, _ *fs.URI, isCopy bool) error {
	s.calls = append(s.calls, "move")
	s.moveIsCopy = isCopy
	return s.moveErr
}

func (s *copyMoveOperationsStub) Rename(context.Context, *fs.URI, string) (fs.File, error) {
	s.calls = append(s.calls, "rename")
	return nil, s.renameErr
}

func (s *copyMoveOperationsStub) SharedAddressTranslation(context.Context, *fs.URI, ...fs.Option) (fs.File, *fs.URI, error) {
	s.translateHits++
	return nil, s.translateURI, s.translateErr
}

func TestParseOverwrite(t *testing.T) {
	tests := []struct {
		value string
		want  bool
		err   bool
	}{
		{value: "", want: true},
		{value: "T", want: true},
		{value: "F", want: false},
		{value: "true", err: true},
	}

	for _, test := range tests {
		t.Run(test.value, func(t *testing.T) {
			got, err := parseOverwrite(test.value)
			if (err != nil) != test.err {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != test.want {
				t.Fatalf("unexpected overwrite value: %v", got)
			}
		})
	}
}

func TestPerformCopyMove(t *testing.T) {
	src := mustWebDAVTestURI(t, "cloudreve://my/source.temp")
	dst := mustWebDAVTestURI(t, "cloudreve://my/source.txt")
	dstFolder := dst.DirUri()

	t.Run("overwrite disabled", func(t *testing.T) {
		operations := &copyMoveOperationsStub{translateErr: &ent.NotFoundError{}}
		status, err := performCopyMove(context.Background(), operations, src, dst, dstFolder, false, false, true, "u1")
		if status != http.StatusPreconditionFailed || !errors.Is(err, errDestinationExists) {
			t.Fatalf("unexpected result: status=%d err=%v", status, err)
		}
		if len(operations.calls) != 0 {
			t.Fatalf("unexpected operations: %v", operations.calls)
		}
	})

	t.Run("overwrite existing move", func(t *testing.T) {
		operations := &copyMoveOperationsStub{translateErr: &ent.NotFoundError{}}
		status, err := performCopyMove(context.Background(), operations, src, dst, dstFolder, false, true, true, "u1")
		if err != nil || status != http.StatusNoContent {
			t.Fatalf("unexpected result: status=%d err=%v", status, err)
		}
		if got := operations.calls; len(got) != 3 || got[0] != "delete" || got[1] != "move" || got[2] != "rename" {
			t.Fatalf("unexpected operation order: %v", got)
		}
		if operations.moveIsCopy {
			t.Fatal("move was executed as copy")
		}
	})

	t.Run("new copy", func(t *testing.T) {
		operations := &copyMoveOperationsStub{translateErr: &ent.NotFoundError{}}
		status, err := performCopyMove(context.Background(), operations, src, dst, dstFolder, true, true, false, "u1")
		if err != nil || status != http.StatusCreated {
			t.Fatalf("unexpected result: status=%d err=%v", status, err)
		}
		if got := operations.calls; len(got) != 2 || got[0] != "move" || got[1] != "rename" {
			t.Fatalf("unexpected operation order: %v", got)
		}
		if !operations.moveIsCopy {
			t.Fatal("copy was executed as move")
		}
	})

	t.Run("intermediate src name occupied", func(t *testing.T) {
		// dstFolder already holds a different file named src.Name(): the
		// intermediate dstFolder/srcName state would collide mid-operation.
		operations := &copyMoveOperationsStub{translateURI: mustWebDAVTestURI(t, "cloudreve://my/elsewhere")}
		status, err := performCopyMove(context.Background(), operations, src, dst, dstFolder, false, true, true, "u1")
		if status != http.StatusPreconditionFailed || !errors.Is(err, errDestinationExists) {
			t.Fatalf("unexpected result: status=%d err=%v", status, err)
		}
		if len(operations.calls) != 0 {
			t.Fatalf("unexpected operations: %v", operations.calls)
		}
	})

	t.Run("intermediate is src itself", func(t *testing.T) {
		// Same-folder rename: dstFolder/srcName resolves back to the source.
		operations := &copyMoveOperationsStub{translateURI: src}
		status, err := performCopyMove(context.Background(), operations, src, dst, dstFolder, false, true, true, "u1")
		if err != nil || status != http.StatusNoContent {
			t.Fatalf("unexpected result: status=%d err=%v", status, err)
		}
	})

	t.Run("same-name move skips intermediate check", func(t *testing.T) {
		sameNameDst := mustWebDAVTestURI(t, "cloudreve://my/other/source.temp")
		sameNameFolder := sameNameDst.DirUri()
		operations := &copyMoveOperationsStub{translateURI: mustWebDAVTestURI(t, "cloudreve://my/other/source.temp")}
		status, err := performCopyMove(context.Background(), operations, src, sameNameDst, sameNameFolder, false, true, true, "u1")
		if err != nil || status != http.StatusNoContent {
			t.Fatalf("unexpected result: status=%d err=%v", status, err)
		}
		if operations.translateHits != 0 {
			t.Fatalf("intermediate check ran for same-name move")
		}
	})
}

func TestStripPrefixContainment(t *testing.T) {
	user := &ent.User{}
	user.Edges.DavAccounts = []*ent.DavAccount{{URI: "cloudreve://my/mount"}}

	t.Run("normal child path", func(t *testing.T) {
		rel, uri, status, err := stripPrefix("/dav/sub/file.txt", user)
		if err != nil || status != http.StatusOK {
			t.Fatalf("unexpected result: status=%d err=%v", status, err)
		}
		if rel != "sub/file.txt" || uri.String() != "cloudreve://my/mount/sub/file.txt" {
			t.Fatalf("unexpected uri: rel=%q uri=%q", rel, uri.String())
		}
	})

	t.Run("dot segments inside mount", func(t *testing.T) {
		_, uri, status, err := stripPrefix("/dav/sub/../file.txt", user)
		if err != nil || status != http.StatusOK {
			t.Fatalf("unexpected result: status=%d err=%v", status, err)
		}
		if uri.String() != "cloudreve://my/mount/file.txt" {
			t.Fatalf("unexpected uri: %q", uri.String())
		}
	})

	t.Run("parent traversal rejected", func(t *testing.T) {
		_, uri, status, err := stripPrefix("/dav/../outside.txt", user)
		if status != http.StatusForbidden || err != errPrefixMismatch || uri != nil {
			t.Fatalf("unexpected result: status=%d err=%v uri=%v", status, err, uri)
		}
	})
}

func mustWebDAVTestURI(t *testing.T, raw string) *fs.URI {
	t.Helper()
	uri, err := fs.NewUriFromString(raw)
	if err != nil {
		t.Fatal(err)
	}
	return uri
}

func TestParseContentRange(t *testing.T) {
	tests := []struct {
		header string
		want   *contentRange
		err    bool
	}{
		{"", nil, false},
		{"bytes 0-1048575/3145728", &contentRange{0, 1048575, 3145728}, false},
		{"bytes 1048576-2097151/3145728", &contentRange{1048576, 2097151, 3145728}, false},
		{"bytes 0-99/100", &contentRange{0, 99, 100}, false},
		{" bytes 0-9/10 ", &contentRange{0, 9, 10}, false},
		{"bytes 0-9/*", nil, true},
		{"items 0-9/10", nil, true},
		{"bytes 0-9", nil, true},
		{"bytes */10", nil, true},
		{"bytes 9-0/10", nil, true},
		{"bytes 0-10/10", nil, true},
		{"bytes -1-9/10", nil, true},
		{"bytes 0-9/0", nil, true},
		{"bytes a-b/c", nil, true},
	}

	for _, tt := range tests {
		got, err := parseContentRange(tt.header)
		if tt.err {
			if err == nil {
				t.Fatalf("header %q: expected error, got %+v", tt.header, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("header %q: unexpected error: %v", tt.header, err)
		}
		if tt.want == nil {
			if got != nil {
				t.Fatalf("header %q: expected nil, got %+v", tt.header, got)
			}
			continue
		}
		if got == nil || *got != *tt.want {
			t.Fatalf("header %q: got %+v, want %+v", tt.header, got, tt.want)
		}
	}
}

func TestDavWriteForbidden(t *testing.T) {
	readOnlyAccount := &boolset.BooleanSet{}
	boolset.Set(types.DavAccountReadOnly, true, readOnlyAccount)
	readOnlyGroup := &boolset.BooleanSet{}
	boolset.Set(types.GroupPermissionWebDAVReadOnly, true, readOnlyGroup)

	mkUser := func(group *boolset.BooleanSet, account *boolset.BooleanSet) *ent.User {
		u := &ent.User{}
		if group != nil {
			u.SetGroup(&ent.Group{Permissions: group})
		}
		if account != nil {
			u.Edges.DavAccounts = []*ent.DavAccount{{Options: account}}
		}
		return u
	}

	if !davWriteForbidden(mkUser(nil, readOnlyAccount)) {
		t.Fatal("read-only dav account not blocked")
	}
	if !davWriteForbidden(mkUser(readOnlyGroup, &boolset.BooleanSet{})) {
		t.Fatal("read-only group not blocked")
	}
	if davWriteForbidden(mkUser(&boolset.BooleanSet{}, &boolset.BooleanSet{})) {
		t.Fatal("normal user blocked")
	}
	if davWriteForbidden(nil) {
		t.Fatal("nil user blocked")
	}
}

func TestHandleUnlockForbiddenForReadOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	readOnlyGroup := &boolset.BooleanSet{}
	boolset.Set(types.GroupPermissionWebDAVReadOnly, true, readOnlyGroup)
	u := &ent.User{ID: 1}
	u.SetGroup(&ent.Group{Permissions: readOnlyGroup})

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("UNLOCK", "/dav/file.txt", nil)
	c.Request.Header.Set("Lock-Token", "<opaquelocktoken:test>")

	status, err := handleUnlock(c, u, nil)
	if err != nil || status != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for read-only user, got status=%d err=%v", status, err)
	}
}

type rangedPutSettingStub struct{ setting.Provider }

func (rangedPutSettingStub) UploadSessionTTL(context.Context) time.Duration { return time.Hour }
func (rangedPutSettingStub) HashIDSalt(context.Context) string              { return "test-salt" }

type rangedPutManagerStub struct {
	manager.FileManager
	kv         cache.Driver
	createdIDs []string
	buf        [10]byte
	completed  bool
}

func (m *rangedPutManagerStub) CreateUploadSession(_ context.Context, req *fs.UploadRequest, _ ...fs.Option) (*fs.UploadCredential, error) {
	// Generic session creation always assigns a fresh random session ID,
	// ignoring any caller-supplied UploadSessionID.
	id := "random-uuid-session-1"
	m.createdIDs = append(m.createdIDs, id)
	sess := fs.UploadSession{
		Props: &fs.UploadProps{
			Uri:             req.Props.Uri,
			Size:            req.Props.Size,
			UploadSessionID: id,
			ExpireAt:        req.Props.ExpireAt,
		},
		Policy: &ent.StoragePolicy{Type: types.PolicyTypeLocal},
	}
	if err := m.kv.Set(manager.UploadSessionCachePrefix+id, sess, 3600); err != nil {
		return nil, err
	}
	return &fs.UploadCredential{SessionID: id}, nil
}

func (m *rangedPutManagerStub) Upload(_ context.Context, req *fs.UploadRequest, _ *ent.StoragePolicy, _ *fs.UploadSession) error {
	data, err := io.ReadAll(req.File)
	if err != nil {
		return err
	}
	copy(m.buf[req.Offset:], data)
	return nil
}

func (m *rangedPutManagerStub) MarkRangeUploaded(_ context.Context, session *fs.UploadSession, offset, length int64) (bool, error) {
	raw, ok := m.kv.Get(manager.UploadSessionCachePrefix + session.Props.UploadSessionID)
	if !ok {
		return false, nil
	}
	s := raw.(fs.UploadSession)
	s.RangesReceived = append(s.RangesReceived, [2]int64{offset, offset + length})
	if err := m.kv.Set(manager.UploadSessionCachePrefix+session.Props.UploadSessionID, s, 3600); err != nil {
		return false, err
	}
	if len(s.RangesReceived) == 2 {
		return true, nil
	}
	return false, nil
}

func (m *rangedPutManagerStub) CompleteUpload(_ context.Context, session *fs.UploadSession) (fs.File, error) {
	m.completed = true
	_ = m.kv.Delete(manager.UploadSessionCachePrefix, session.Props.UploadSessionID)
	return rangedPutFileStub{}, nil
}

type rangedPutFileStub struct{ fs.File }

func (rangedPutFileStub) PrimaryEntity() fs.Entity { return nil }
func (rangedPutFileStub) UpdatedAt() time.Time     { return time.Unix(1700000000, 0) }
func (rangedPutFileStub) Size() int64              { return 10 }
func (rangedPutFileStub) PrimaryEntityID() int     { return 42 }
func (rangedPutFileStub) ID() int                  { return 1 }

func (m *rangedPutManagerStub) SharedAddressTranslation(context.Context, *fs.URI, ...fs.Option) (fs.File, *fs.URI, error) {
	return rangedPutFileStub{}, nil, nil
}

func TestHandleRangedPutMappingToRandomSessionID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := logging.NewConsoleLogger(logging.LevelError)
	kv := cache.NewMemoStore("", logger)
	dep := dependency.NewDependency(
		dependency.WithKV(kv),
		dependency.WithLogger(logger),
		dependency.WithSettingProvider(rangedPutSettingStub{}),
	)
	m := &rangedPutManagerStub{kv: kv}
	u := &ent.User{ID: 7}
	uri := mustWebDAVTestURI(t, "cloudreve://my/ranged.bin")

	runChunk := func(start, end int64, body string) int {
		engine := gin.New()
		engine.ContextWithFallback = true
		w := httptest.NewRecorder()
		c := gin.CreateTestContextOnly(w, engine)
		c.Request = httptest.NewRequest(http.MethodPut, "/dav/ranged.bin", strings.NewReader(body))
		c.Request.ContentLength = int64(len(body))
		c.Request.Header.Set("Content-Length", strconv.Itoa(len(body)))
		util.WithValue(c, dependency.DepCtx{}, dep)
		rc, sz, err := request.SniffContentLength(c.Request)
		if err != nil {
			t.Fatal(err)
		}
		status, err := handleRangedPut(c, c, u, m, m, uri, rc, sz, &contentRange{start: start, end: end, total: 10})
		if err != nil {
			t.Fatalf("handleRangedPut(%d-%d) failed: status=%d err=%v", start, end, status, err)
		}
		return status
	}

	if st := runChunk(0, 4, "hello"); st != http.StatusCreated {
		t.Fatalf("first chunk status=%d want 201", st)
	}
	if m.completed {
		t.Fatal("completed after first chunk")
	}
	if st := runChunk(5, 9, "world"); st != http.StatusCreated {
		t.Fatalf("second chunk status=%d want 201", st)
	}
	if !m.completed {
		t.Fatal("did not complete after second chunk")
	}
	if string(m.buf[:]) != "helloworld" {
		t.Fatalf("assembled payload=%q want helloworld", string(m.buf[:]))
	}
	if len(m.createdIDs) != 1 {
		t.Fatalf("expected 1 upload session created, got %d", len(m.createdIDs))
	}
	if _, ok := kv.Get(davPutMapKey(u.ID, uri)); ok {
		t.Fatal("mapping key not cleaned up after completion")
	}
}
