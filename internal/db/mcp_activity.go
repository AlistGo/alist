package db

import (
	"github.com/alist-org/alist/v3/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"time"
)

const activityTTL = 7 * 24 * time.Hour

func AppendMCPActivity(entry *model.MCPActivity) error {
	return db.Transaction(func(tx *gorm.DB) error {
		// Serialize the per-owner limit and avoid adding records for deleted users.
		var owner model.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Take(&owner, entry.UserID).Error; err != nil {
			return err
		}
		if err := tx.Create(entry).Error; err != nil {
			return err
		}
		var cutoff []uint
		if err := tx.Model(&model.MCPActivity{}).Where("user_id = ?", entry.UserID).Order("id DESC").Offset(500).Limit(1).Pluck("id", &cutoff).Error; err != nil {
			return err
		}
		if len(cutoff) > 0 {
			return tx.Where("user_id = ? AND id <= ?", entry.UserID, cutoff[0]).Delete(&model.MCPActivity{}).Error
		}
		return nil
	})
}

func ListMCPActivity(owner uint, before uint) ([]model.MCPActivity, error) {
	rows := []model.MCPActivity{}
	q := db.Where("user_id = ? AND created_at > ?", owner, time.Now().UTC().Add(-activityTTL))
	if before > 0 {
		q = q.Where("id < ?", before)
	}
	err := q.Order("id DESC").Limit(51).Find(&rows).Error
	return rows, err
}

func PruneMCPActivity() error {
	return db.Where("created_at <= ?", time.Now().UTC().Add(-activityTTL)).Delete(&model.MCPActivity{}).Error
}
