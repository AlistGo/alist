//go:build cgo

package mcp

import (
	"bytes"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestDurableReview(t *testing.T) {
	old := conf.Conf
	conf.Conf = conf.DefaultConfig()
	name := filepath.Join(t.TempDir(), "test.db")
	open := func() {
		conn, err := gorm.Open(sqlite.Open(name+"?_journal=WAL&_busy_timeout=5000"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		require.NoError(t, err)
		db.Init(conn)
	}
	open()
	t.Cleanup(func() { db.Close(); conf.Conf = old })
	key := model.MCPKey{UserID: 999, PolicyVersion: 1, PolicyJSON: "private-policy"}
	_, err := db.CreateMCPKey(&key)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	draft := Plan{owner: key.UserID, KeyID: key.ID, ID: "draft", policyJSON: key.PolicyJSON, Text: "private draft", Bytes: 13, Created: now, Expires: now.Add(time.Minute), State: "pending", Items: []PlanItem{{Target: "/test/private.md", Size: 13, State: "ready", to: planVersion{ID: 3, ObjectID: "folder"}}}}
	require.NoError(t, savePlan(draft))
	rows, err := db.MCPReviews(draft.owner, key.ID, draft.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	row := rows[0]
	require.NotEmpty(t, row.Draft)
	require.False(t, bytes.Contains(row.Draft, []byte(draft.Text)))
	require.False(t, bytes.Contains(row.Payload, []byte("private")))
	row.KeyID++
	_, err = openReview(row)
	require.Error(t, err)
	row = rows[0]
	row.Draft[0] ^= 1
	_, err = openReview(row)
	require.Error(t, err)
	copyPlan := draft.snapshot()
	copyPlan.ID = "batch"
	copyPlan.Text = ""
	copyPlan.Relay = true
	copyPlan.Items = []PlanItem{{Source: "/one", Target: "/two", State: "ready", from: planVersion{ID: 1, ObjectID: "file", Modified: 123, Hash: "version"}}, {State: "ready"}, {State: "ready"}}
	require.NoError(t, savePlan(copyPlan))
	copyPlan.State = "queued"
	require.NoError(t, advancePlan(copyPlan, "pending"))
	copyPlan.State = "running"
	copyPlan.Items[0].State = "succeeded"
	copyPlan.Items[1].State = "running"
	require.NoError(t, advancePlan(copyPlan, "queued"))
	queued := draft.snapshot()
	queued.ID = "queue"
	require.NoError(t, savePlan(queued))
	queued.State = "queued"
	require.NoError(t, advancePlan(queued, "pending"))
	db.Close()
	open()
	require.NoError(t, db.InterruptMCPReviews())
	restored, ok := getPlan(draft.owner, key.ID, draft.ID)
	require.True(t, ok)
	require.Equal(t, draft, restored)
	for _, id := range []string{copyPlan.ID, queued.ID} {
		p, ok := getPlan(draft.owner, key.ID, id)
		require.True(t, ok)
		require.Equal(t, "interrupted", p.State)
		require.Empty(t, p.Text)
		if id == copyPlan.ID {
			require.Equal(t, "succeeded", p.Items[0].State)
			require.Equal(t, copyPlan.Items[0].from, p.Items[0].from)
			require.Equal(t, "interrupted", p.Items[1].State)
			require.Equal(t, "cancelled", p.Items[2].State)
		}
		_, ok = DecidePlan(t.Context(), p.owner, p.KeyID, p.ID, true)
		require.False(t, ok)
	}
	require.Error(t, advancePlan(copyPlan, "running"))
	_, ok = getPlan(draft.owner+1, key.ID, draft.ID)
	require.False(t, ok)
	_, ok = getPlan(draft.owner, key.ID+1, draft.ID)
	require.False(t, ok)
	secret := conf.Conf.JwtSecret
	conf.Conf.JwtSecret = "rotated"
	_, ok = getPlan(draft.owner, key.ID, draft.ID)
	require.False(t, ok)
	conf.Conf.JwtSecret = secret
	var won atomic.Int32
	var group sync.WaitGroup
	for i := 0; i < 8; i++ {
		group.Go(func() {
			p := draft.snapshot()
			p.State = "rejected"
			if advancePlan(p, "pending") == nil {
				won.Add(1)
			}
		})
	}
	group.Wait()
	require.Equal(t, int32(1), won.Load())
	rows, err = db.MCPReviews(draft.owner, key.ID, draft.ID)
	require.NoError(t, err)
	require.Empty(t, rows[0].Draft)
	expired := draft.snapshot()
	expired.ID = "expire"
	expired.Created = now.Add(-time.Minute)
	expired.Expires = now.Add(-time.Second)
	row, err = sealReview(expired)
	require.NoError(t, err)
	require.NoError(t, db.GetDb().Create(&row).Error)
	_, ok = DecidePlan(t.Context(), expired.owner, key.ID, expired.ID, false)
	require.False(t, ok)
	require.NoError(t, db.PruneMCPReviews())
	rows, err = db.MCPReviews(draft.owner, key.ID, expired.ID)
	require.NoError(t, err)
	require.Equal(t, "expired", rows[0].State)
	require.Empty(t, rows[0].Draft)
	for i := 0; i < 10; i++ {
		p := draft.snapshot()
		p.ID = "pending-" + string(rune('a'+i))
		require.NoError(t, savePlan(p))
	}
	over := draft.snapshot()
	over.ID = "over"
	require.ErrorIs(t, savePlan(over), db.ErrReviewLimit)
	require.NoError(t, db.GetDb().Model(&model.MCPReview{}).Where("user_id = ?", draft.owner).Update("created_ms", now.Add(-2*time.Hour).UnixMilli()).Error)
	require.NoError(t, db.PruneMCPReviews())
	var n int64
	require.NoError(t, db.GetDb().Model(&model.MCPReview{}).Count(&n).Error)
	require.Zero(t, n)
	require.NoError(t, savePlan(draft))
	require.NoError(t, db.DeleteUserById(draft.owner))
	require.NoError(t, db.GetDb().Model(&model.MCPReview{}).Count(&n).Error)
	require.Zero(t, n)
}
