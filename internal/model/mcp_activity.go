package model

import "time"

// MCPActivity deliberately excludes headers, parameters, tool output and file contents.
type MCPActivity struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	UserID    uint      `json:"-" gorm:"not null;index"`
	KeyID     uint      `json:"key_id" gorm:"not null"`
	CreatedAt time.Time `json:"created_at" gorm:"index"`
	Action    string    `json:"action" gorm:"size:48"`
	Outcome   string    `json:"outcome" gorm:"size:32"`
	Location  []byte    `json:"-"`
}
