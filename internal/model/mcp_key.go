package model

import "time"

const MCPKeyPrefix = "al_mp_"
const ScopedMCPKeyPrefix = MCPKeyPrefix + "v1."

type MCPRoot struct {
	Path      string `json:"path"`
	StorageID uint   `json:"storage_id"`
}

// Policy is server-only. Never serialize station-wide paths to the client.
type MCPPolicy struct {
	Analyze         bool      `json:"analyze,omitempty"`
	HashLocal       bool      `json:"hash_local,omitempty"`
	Base            string    `json:"base"`
	Roots           []MCPRoot `json:"roots"`
	RequestMkdir    bool      `json:"request_mkdir,omitempty"`
	RequestOrganize bool      `json:"request_organize,omitempty"`
	RequestWrite    bool      `json:"request_write,omitempty"`
	ReadDocument    bool      `json:"read_document,omitempty"`
	ReadLargeText   bool      `json:"read_large_text,omitempty"`
	ReadText        bool      `json:"read_text"`
}

// Operations returns the canonical ordering shared by key validation and display.
func (p MCPPolicy) Operations() []string {
	ops := []string{}
	if p.Analyze {
		ops = append(ops, "analyze")
	}
	ops = append(ops, "browse")
	if p.Analyze && p.HashLocal {
		ops = append(ops, "hash_local")
	}
	if p.ReadDocument {
		ops = append(ops, "read_document")
	}
	if p.ReadText {
		if p.ReadLargeText {
			ops = append(ops, "read_large_text")
		}
		ops = append(ops, "read_text")
	}
	if p.RequestMkdir {
		ops = append(ops, "request_mkdir")
	}
	if p.RequestOrganize {
		ops = append(ops, "request_organize")
	}
	if p.RequestWrite {
		ops = append(ops, "request_write")
	}
	return ops
}

type MCPKey struct {
	ID            uint       `json:"id" gorm:"primaryKey"`
	UserID        uint       `json:"user_id" gorm:"not null;index"`
	Hash          string     `json:"-" gorm:"size:64;not null;uniqueIndex"`
	PreviousHash  string     `json:"-" gorm:"size:64;index"`
	PreviousUntil *time.Time `json:"previous_until,omitempty"`
	Label         string     `json:"label" gorm:"size:128"`
	CreatedAt     time.Time  `json:"created_at"`
	ExpiresAt     *time.Time `json:"expires_at"`
	LastUsedAt    *time.Time `json:"last_used_at"`
	LastCallAt    *time.Time `json:"last_call_at"`
	Paused        bool       `json:"paused" gorm:"not null;default:false"`
	Revision      uint       `json:"revision" gorm:"not null;default:0"`
	PolicyVersion int        `json:"policy_version" gorm:"not null;default:0"`
	PolicyJSON    string     `json:"-" gorm:"type:text"`
}
