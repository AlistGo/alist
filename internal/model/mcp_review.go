package model

// MCPReview stores only routing and lifecycle metadata in the clear. Payload
// and Draft are sealed separately so expiry never needs to decrypt a draft.
type MCPReview struct {
	ID        string `gorm:"primaryKey;size:40"`
	UserID    uint   `gorm:"not null;index"`
	KeyID     uint   `gorm:"not null;index"`
	State     string `gorm:"not null;size:20;index"`
	CreatedMS int64  `gorm:"not null;index"`
	ExpiresMS int64  `gorm:"not null;index"`
	Payload   []byte `json:"-"`
	Draft     []byte `json:"-"`
}
