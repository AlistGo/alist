package db

import (
	"errors"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrReviewLimit = errors.New("MCP review limit reached")
var reviewInsert sync.Mutex

// Admission limits are per AList instance. Only one server should manage a
// review store. State changes still use database compare-and-set operations.
func InsertMCPReview(row *model.MCPReview, revision uint) error {
	reviewInsert.Lock()
	defer reviewInsert.Unlock()
	now := time.Now().UTC()
	return db.Transaction(func(tx *gorm.DB) error {
		if err := pruneReviews(tx, now); err != nil {
			return err
		}
		var key model.MCPKey
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").
			Where("id = ? AND user_id = ? AND policy_version = 1 AND paused = ? AND revision = ?", row.KeyID, row.UserID, false, revision).
			Where("expires_at IS NULL OR expires_at > ?", now).Take(&key).Error; err != nil {
			return err
		}
		var total, owned, pending int64
		if err := tx.Model(&model.MCPReview{}).Count(&total).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.MCPReview{}).Where("user_id = ?", row.UserID).Count(&owned).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.MCPReview{}).Where("user_id = ? AND state = ?", row.UserID, "pending").Count(&pending).Error; err != nil {
			return err
		}
		if total >= 1024 || owned >= 64 || pending >= 10 {
			return ErrReviewLimit
		}
		if row.ExpiresMS <= time.Now().UnixMilli() {
			return gorm.ErrRecordNotFound
		}
		return tx.Create(row).Error
	})
}

func pruneReviews(tx *gorm.DB, now time.Time) error {
	if err := tx.Where("created_ms <= ? AND state NOT IN ?", now.Add(-time.Hour).UnixMilli(), []string{"queued", "running"}).Delete(&model.MCPReview{}).Error; err != nil {
		return err
	}
	return tx.Model(&model.MCPReview{}).Where("state = ? AND expires_ms <= ?", "pending", now.UnixMilli()).
		Updates(map[string]any{"state": "expired", "draft": nil}).Error
}

func PruneMCPReviews() error { return pruneReviews(db, time.Now()) }

// Called by the HTTP server, never by admin CLI commands or stdio clients.
func InterruptMCPReviews() error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.MCPReview{}).Where("state IN ?", []string{"queued", "running"}).
			Updates(map[string]any{"state": "interrupted", "draft": nil}).Error; err != nil {
			return err
		}
		return pruneReviews(tx, time.Now())
	})
}

func recentReviews(owner uint) *gorm.DB {
	return db.Where("user_id = ?", owner).
		Where("created_ms > ? OR state IN ?", time.Now().Add(-time.Hour).UnixMilli(), []string{"queued", "running"})
}

// The overview has the same owner and key visibility as a per-key review.
// Do not load draft bodies for a status refresh.
func MCPTaskRows(owner uint) ([]model.MCPReview, error) {
	active := db.Model(&model.MCPKey{}).Select("id").
		Where("user_id = ? AND policy_version = 1 AND paused = ?", owner, false).
		Where("expires_at IS NULL OR expires_at > ?", time.Now().UTC())
	var rows []model.MCPReview
	err := recentReviews(owner).Omit("Draft").Where("key_id IN (?)", active).
		Order("created_ms DESC, id DESC").Find(&rows).Error
	return rows, err
}

func MCPReviews(owner, key uint, id string) ([]model.MCPReview, error) {
	q := recentReviews(owner).Where("key_id = ?", key)
	if id != "" {
		q = q.Where("id = ?", id)
	}
	var rows []model.MCPReview
	err := q.Order("created_ms DESC, id DESC").Find(&rows).Error
	return rows, err
}

// A stale worker must never resurrect an expired, revoked or interrupted job.
func AdvanceMCPReview(row *model.MCPReview, previous string) error {
	q := db.Model(&model.MCPReview{}).Where("id = ? AND user_id = ? AND key_id = ? AND state = ?", row.ID, row.UserID, row.KeyID, previous)
	if previous == "pending" {
		q = q.Where("expires_ms > ?", time.Now().UnixMilli())
	}
	result := q.Updates(map[string]any{"state": row.State, "payload": row.Payload, "draft": nil})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}
