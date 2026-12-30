package model

import "time"

const MCPKeyPrefix = "al_mp_"

type MCPKey struct {
	ID         uint       `json:"id" gorm:"primaryKey"`
	UserID     uint       `json:"user_id" gorm:"not null;index"`
	Hash       string     `json:"-" gorm:"size:64;not null;uniqueIndex"`
	Label      string     `json:"label" gorm:"size:128"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}
