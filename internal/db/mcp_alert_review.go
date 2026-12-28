package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrAlertChanged = errors.New("MCP alert data changed")

func validAlertKinds(kinds []string) bool {
	if kinds == nil || len(kinds) > len(alertKinds) {
		return false
	}
	for i, k := range kinds {
		if !slices.Contains(alertKinds, k) || slices.Contains(kinds[:i], k) {
			return false
		}
	}
	return true
}

func (r MCPKeyAlertRules) valid() bool {
	return r.Hours >= 1 && r.Hours <= 168 && r.Failures >= 1 && r.Failures <= mcpAuditLimit &&
		r.Throttles >= 1 && r.Throttles <= mcpAuditLimit && r.IdleDays >= 1 && r.IdleDays <= 365 &&
		r.ExpiryDays >= 1 && r.ExpiryDays <= 365 && validAlertKinds(r.Disabled)
}

func ReadMCPAlertRules(ctx context.Context) (MCPKeyAlertRules, error) {
	return readAlertRules(db.WithContext(ctx))
}

func readAlertRules(tx *gorm.DB) (MCPKeyAlertRules, error) {
	var record model.MCPAlertConfig
	var rules MCPKeyAlertRules
	result := tx.Where("id = 1").Limit(1).Find(&record)
	if result.Error != nil {
		return rules, result.Error
	}
	if result.RowsAffected == 0 {
		return KeyAlertRules(), nil
	}
	if json.Unmarshal([]byte(record.Body), &rules) != nil || !rules.valid() || rules.Revision != record.Revision {
		return rules, errors.New("invalid stored MCP alert rules")
	}
	return rules, nil
}

func alertWrite(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrAlertChanged
	}
	return nil
}

func SaveMCPAlertRules(ctx context.Context, rules MCPKeyAlertRules) error {
	if !rules.valid() {
		return gorm.ErrInvalidData
	}
	prev := rules.Revision
	rules.Revision++
	data, err := json.Marshal(rules)
	if err != nil {
		return err
	}
	row := model.MCPAlertConfig{ID: 1, Revision: rules.Revision, Body: string(data)}
	tx := db.WithContext(ctx)
	if prev == 0 {
		return alertWrite(tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row))
	}
	return alertWrite(tx.Model(&model.MCPAlertConfig{}).Where("id = 1 AND revision = ?", prev).Select("Revision", "Body").Updates(&row))
}

func adminKeyProjection(tx *gorm.DB) *gorm.DB {
	return tx.Model(&model.MCPKey{}).Select("id", "user_id", "label", "policy_version", "revision", "paused", "created_at", "expires_at", "last_call_at", "last_used_at")
}

type MCPAlertSignals struct {
	LatestFailure  uint
	LatestLimit    uint
	ReviewRevision uint
	DoneFailures   bool
	DoneThrottles  bool
	DoneIdle       bool
	DoneExpiring   bool
}

type MCPAlertStatus struct {
	Version string   `json:"version"`
	Handled []string `json:"handled"`
}

func (a MCPKeyAlerts) has(kind string) bool {
	switch kind {
	case "failures":
		return a.Failures > 0
	case "throttles":
		return a.Throttles > 0
	case "idle":
		return a.Idle
	case "expiring":
		return a.Expiring
	}
	return false
}

func (row *AdminMCPKey) setAlerts(rules MCPKeyAlertRules) {
	row.Alerts = rules.visible(row.Signals)
	if row.Alerts == nil {
		return
	}
	a, s := row.Alerts, row.ReviewSignals
	handled := []string{}
	done := map[string]bool{"failures": s.DoneFailures, "throttles": s.DoneThrottles, "idle": s.DoneIdle, "expiring": s.DoneExpiring}
	for _, k := range alertKinds {
		if a.has(k) && done[k] {
			handled = append(handled, k)
		}
	}
	// Optimistic version only. The write re-derives the snapshot and checks ownership.
	if a.Failures == 0 {
		s.LatestFailure = 0
	}
	if a.Throttles == 0 {
		s.LatestLimit = 0
	}
	version := fmt.Sprintf("%d:%d:%d:%d:%d:%d:%d:%d:%d:%t:%t", row.UserID, row.ID, row.Revision, rules.Revision, s.ReviewRevision, s.LatestFailure, s.LatestLimit, a.Failures, a.Throttles, a.Idle, a.Expiring)
	row.Review = &MCPAlertStatus{Version: version, Handled: handled}
}

type MCPAlertDecision struct {
	KeyID   uint     `json:"key_id"`
	UserID  uint     `json:"user_id"`
	Version string   `json:"version"`
	Handled []string `json:"handled"`
}

// Replace the marks for the exact snapshot the administrator reviewed.
// Do not change the credential revision or invalidate outstanding approvals.
func ReviewMCPAlerts(ctx context.Context, d MCPAlertDecision) error {
	if d.KeyID == 0 || d.UserID == 0 || len(d.Version) == 0 || len(d.Version) > 256 || !validAlertKinds(d.Handled) {
		return gorm.ErrInvalidData
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var key model.MCPKey
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Where("id = ? AND user_id = ? AND paused = ?", d.KeyID, d.UserID, false).Take(&key).Error; err != nil {
			return err
		}
		rules, err := readAlertRules(tx)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		owner := tx.Model(&model.User{}).Select("id").Where("id = ? AND disabled = ?", d.UserID, false)
		q := adminKeyProjection(tx).Where("id = ? AND user_id IN (?)", d.KeyID, owner)
		var row AdminMCPKey
		if err := rules.query(q, now, "").Take(&row).Error; err != nil {
			return err
		}
		row.setAlerts(rules)
		if row.Review == nil || row.Review.Version != d.Version || row.ExpiresAt != nil && !row.ExpiresAt.After(now) {
			return ErrAlertChanged
		}
		s := row.ReviewSignals
		mark := model.MCPAlertReview{KeyID: row.ID, UserID: row.UserID, Revision: s.ReviewRevision + 1, RulesRevision: rules.Revision, KeyRevision: row.Revision, ReviewedAt: now}
		for _, kind := range d.Handled {
			if !row.Alerts.has(kind) {
				return gorm.ErrInvalidData
			}
			switch kind {
			case "failures":
				mark.FailureEvent = s.LatestFailure
			case "throttles":
				mark.ThrottleEvent = s.LatestLimit
			case "idle":
				mark.Idle = true
			case "expiring":
				mark.Expiring = true
			}
		}
		if s.ReviewRevision == 0 {
			return alertWrite(tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&mark))
		}
		return alertWrite(tx.Model(&model.MCPAlertReview{}).Where("key_id = ? AND user_id = ? AND revision = ?", d.KeyID, d.UserID, s.ReviewRevision).Select("*").Omit("key_id", "user_id").Updates(&mark))
	})
}
