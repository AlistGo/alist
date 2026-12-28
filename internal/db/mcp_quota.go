package db

import (
	"context"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type MCPQuotaStatus struct {
	model.MCPQuota
	Usage   model.MCPUsage     `json:"usage"`
	Blocked *model.MCPThrottle `json:"blocked,omitempty"`
}

func MCPQuotaFor(userID uint, q model.MCPQuota) (*MCPQuotaStatus, error) {
	if !q.Enabled() {
		return nil, nil
	}
	status := &MCPQuotaStatus{MCPQuota: q}
	if err := db.Where("user_id = ?", userID).Limit(1).Find(&status.Usage).Error; err != nil {
		return nil, err
	}
	now := time.Now()
	status.Usage.Advance(now)
	status.Blocked = status.Usage.Blocked(q, now)
	return status, nil
}

// Reserve both counters together before dispatch. No transaction is held
// while a tool runs. Starting with a write also serializes SQLite writers.
func TakeMCPCall(ctx context.Context, userID uint, q model.MCPQuota) (*model.MCPThrottle, error) {
	if !q.Enabled() {
		return nil, nil
	}
	var blocked *model.MCPThrottle
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.MCPUsage{UserID: userID}).Error; err != nil {
			return err
		}
		lock := clause.Locking{Strength: "UPDATE"}
		var usage model.MCPUsage
		if err := tx.Clauses(lock).Where("user_id = ?", userID).Take(&usage).Error; err != nil {
			return err
		}
		// Do not recreate a deleted user's counter from an in-flight request.
		if err := tx.Select("id").Take(&model.User{}, userID).Error; err != nil {
			return err
		}
		now := time.Now()
		usage.Advance(now)
		if blocked = usage.Blocked(q, now); blocked != nil {
			return nil
		}
		usage.MinuteCalls++
		usage.DayCalls++
		return tx.Model(&usage).Select("MinuteStart", "DayStart", "MinuteCalls", "DayCalls").Updates(&usage).Error
	})
	return blocked, err
}
