package model

import "time"

// Each non-zero value is a per-account ceiling, shared across credentials.
type MCPQuota struct {
	PerMinute uint `gorm:"not null;default:0" json:"per_minute"`
	PerDay    uint `gorm:"not null;default:0" json:"per_day"`
}

const MaxMCPCalls = 1_000_000_000

func (q MCPQuota) Enabled() bool { return q.PerMinute > 0 || q.PerDay > 0 }

func (q *MCPQuota) Intersect(other MCPQuota) {
	if other.PerMinute > 0 && (q.PerMinute == 0 || other.PerMinute < q.PerMinute) {
		q.PerMinute = other.PerMinute
	}
	if other.PerDay > 0 && (q.PerDay == 0 || other.PerDay < q.PerDay) {
		q.PerDay = other.PerDay
	}
}

// One row per account, irrespective of the number of keys or elapsed windows.
type MCPUsage struct {
	UserID      uint   `gorm:"primaryKey;autoIncrement:false" json:"-"`
	MinuteStart int64  `json:"-"`
	DayStart    int64  `json:"-"`
	MinuteCalls uint64 `json:"minute_calls"`
	DayCalls    uint64 `json:"day_calls"`
}

func (u *MCPUsage) Advance(now time.Time) {
	minute := now.UTC().Truncate(time.Minute).Unix()
	day := now.UTC().Truncate(24 * time.Hour).Unix()
	if minute > u.MinuteStart {
		u.MinuteStart, u.MinuteCalls = minute, 0
	}
	if day > u.DayStart {
		u.DayStart, u.DayCalls = day, 0
	}
}

type MCPThrottle struct {
	Code       string    `json:"code"`
	RetryAfter int64     `json:"retry_after_seconds"`
	RetryAt    time.Time `json:"retry_at"`
}

func (u MCPUsage) Blocked(q MCPQuota, now time.Time) *MCPThrottle {
	until := func(code string, reset int64) *MCPThrottle {
		return &MCPThrottle{Code: code, RetryAfter: reset - now.Unix(), RetryAt: time.Unix(reset, 0).UTC()}
	}
	if q.PerDay > 0 && u.DayCalls >= uint64(q.PerDay) {
		return until("DAILY_QUOTA_EXCEEDED", u.DayStart+86400)
	}
	if q.PerMinute > 0 && u.MinuteCalls >= uint64(q.PerMinute) {
		return until("RATE_LIMITED", u.MinuteStart+60)
	}
	return nil
}
