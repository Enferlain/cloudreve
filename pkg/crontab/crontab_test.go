package crontab

import (
	"sync/atomic"
	"testing"

	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
	"github.com/stretchr/testify/require"
)

func TestWrapNonOverlappingSkipsConcurrentRun(t *testing.T) {
	l := logging.NewConsoleLogger(logging.LevelError)
	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32

	wrapped := wrapNonOverlapping(l, "trash_bin_collect", func() {
		if runs.Add(1) == 1 {
			close(started)
			<-release
		}
	})

	done := make(chan struct{})
	go func() {
		wrapped()
		close(done)
	}()

	<-started
	// Overlapping trigger must return immediately without executing task body.
	wrapped()
	require.Equal(t, int32(1), runs.Load())

	close(release)
	<-done

	// Subsequent trigger after completion runs normally.
	wrapped()
	require.Equal(t, int32(2), runs.Load())
}

func TestIsDisabledCron(t *testing.T) {
	require.True(t, isDisabledCron(""))
	require.True(t, isDisabledCron("   "))
	require.True(t, isDisabledCron("off"))
	require.True(t, isDisabledCron("OFF"))
	require.True(t, isDisabledCron("disabled"))
	require.True(t, isDisabledCron(" Disabled "))
	require.False(t, isDisabledCron("@daily"))
	require.False(t, isDisabledCron("@every 15m"))
}
