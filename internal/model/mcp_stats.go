package model

import "time"

// No request parameters, paths, secrets, client headers or response bodies.
type MCPCall struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	UserID     uint      `gorm:"not null;index" json:"user_id"`
	KeyID      uint      `gorm:"index" json:"key_id,omitempty"`
	Source     string    `gorm:"size:12;not null" json:"source"`
	Tool       string    `gorm:"size:48;not null" json:"tool"`
	Outcome    string    `gorm:"size:16;not null" json:"outcome"`
	LimitKind  string    `gorm:"size:8" json:"limit_kind,omitempty"`
	DurationMS int64     `json:"duration_ms"`
	CreatedAt  time.Time `gorm:"index;not null" json:"created_at"`
}

// Keep counts independent of the bounded per-account event list.
type MCPCallHour struct {
	HourStart int64  `gorm:"primaryKey;autoIncrement:false"`
	UserID    uint   `gorm:"primaryKey;autoIncrement:false;index"`
	Tool      string `gorm:"primaryKey;size:48"`
	Outcome   string `gorm:"primaryKey;size:16"`
	Calls     int64  `gorm:"not null"`
}
