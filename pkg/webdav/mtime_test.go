package webdav

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseWebDAVMtime(t *testing.T) {
	require.Nil(t, parseWebDAVMtime(""))
	require.Nil(t, parseWebDAVMtime("   "))
	require.Nil(t, parseWebDAVMtime("not-a-timestamp"))

	epoch := parseWebDAVMtime("0")
	require.NotNil(t, epoch)
	require.True(t, epoch.Equal(time.Unix(0, 0).UTC()))

	pre1970 := parseWebDAVMtime("-86400")
	require.NotNil(t, pre1970)
	require.True(t, pre1970.Equal(time.Unix(-86400, 0).UTC()))

	pos := parseWebDAVMtime("1700000005")
	require.NotNil(t, pos)
	require.True(t, pos.Equal(time.Unix(1700000005, 0).UTC()))
}
