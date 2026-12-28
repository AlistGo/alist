package model

import "time"

// One site-wide configuration, created on the first explicit change.
type MCPAlertConfig struct {
	ID       uint   `gorm:"primaryKey;autoIncrement:false"`
	Revision uint   `gorm:"not null"`
	Body     string `gorm:"type:text;not null"`
}

// A bounded snapshot, not an event log. Each key has at most one row.
type MCPAlertReview struct {
	KeyID         uint `gorm:"primaryKey;autoIncrement:false"`
	UserID        uint `gorm:"not null;index"`
	Revision      uint
	RulesRevision uint
	KeyRevision   uint
	FailureEvent  uint
	ThrottleEvent uint
	Idle          bool
	Expiring      bool
	ReviewedAt    time.Time
}
