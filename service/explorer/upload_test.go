package explorer

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/inventory/types"
	"github.com/cloudreve/Cloudreve/v4/pkg/cache"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/fs"
	"github.com/cloudreve/Cloudreve/v4/pkg/filemanager/manager"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/cloudreve/Cloudreve/v4/pkg/serializer"
	"github.com/cloudreve/Cloudreve/v4/pkg/util"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSlaveUploadChunkValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logger := logging.NewConsoleLogger(logging.LevelError)
	kv := cache.NewMemoStore("", logger)
	dep := dependency.NewDependency(
		dependency.WithKV(kv),
		dependency.WithLogger(logger),
	)

	sessionID := "slave-session-1"
	require.NoError(t, kv.Set(manager.UploadSessionCachePrefix+sessionID, fs.UploadSession{
		ChunkSize: 100,
		Props: &fs.UploadProps{
			UploadSessionID: sessionID,
			Size:            150,
		},
		Policy: &ent.StoragePolicy{
			Type:     types.PolicyTypeLocal,
			Settings: &types.PolicySetting{ChunkSize: 100},
		},
	}, 60))

	for _, rawChunk := range []string{"", "abc", "-1", "2"} {
		engine := gin.New()
		engine.ContextWithFallback = true
		c := gin.CreateTestContextOnly(httptest.NewRecorder(), engine)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v4/slave/upload/"+sessionID+"?chunk="+rawChunk, nil)
		util.WithValue(c, dependency.DepCtx{}, dep)

		err := (&UploadService{ID: sessionID}).SlaveUpload(c)
		var appErr serializer.AppError
		require.ErrorAs(t, err, &appErr, "chunk=%q", rawChunk)
		require.Equal(t, serializer.CodeInvalidChunkIndex, appErr.Code, "chunk=%q", rawChunk)
	}
}
