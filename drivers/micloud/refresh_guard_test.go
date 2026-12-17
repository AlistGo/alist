package micloud

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRefreshDuringStorageEdit(t *testing.T) {
	var guard refreshGuard
	end, err := guard.beginRefresh(t.Context())
	require.NoError(t, err)
	editing := make(chan context.Context)
	released := make(chan struct{})
	go func() {
		ctx, unlock := guard.BeginStorageEdit(t.Context())
		editing <- ctx
		unlock()
		close(released)
	}()
	select {
	case <-editing:
		t.Fatal("edit bypassed a pending refresh")
	case <-time.After(time.Millisecond * 10):
	}
	end()
	<-editing
	<-released
	ctx, unlock := guard.BeginStorageEdit(t.Context())
	_, err = guard.beginRefresh(t.Context())
	require.Error(t, err)
	done, err := guard.beginRefresh(ctx)
	require.NoError(t, err)
	done()
	unlock()
	end, err = guard.beginRefresh(t.Context())
	require.NoError(t, err)
	end()
}
