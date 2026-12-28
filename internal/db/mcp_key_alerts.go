package db

import (
	"slices"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"gorm.io/gorm"
)

// The UI describes the same thresholds used to select keys before pagination.
type MCPKeyAlertRules struct {
	Revision   uint     `json:"revision"`
	Disabled   []string `json:"disabled"`
	Hours      int      `json:"hours"`
	Failures   int      `json:"failures"`
	Throttles  int      `json:"throttles"`
	IdleDays   int      `json:"idle_days"`
	ExpiryDays int      `json:"expiry_days"`
}

func KeyAlertRules() MCPKeyAlertRules {
	return MCPKeyAlertRules{Disabled: []string{}, Hours: 24, Failures: 3, Throttles: 5, IdleDays: 30, ExpiryDays: 7}
}

type MCPKeyAlerts struct {
	Failures  int  `json:"failures,omitempty"`
	Throttles int  `json:"throttles,omitempty"`
	Idle      bool `json:"idle,omitempty"`
	Expiring  bool `json:"expiring,omitempty"`
}

// SQLite stores offsets in timestamp strings. Compare instants for existing
// keys created with local timestamps as well as newer UTC values.
func keyTimeExpr(tx *gorm.DB, expr string) string {
	if tx.Dialector.Name() == "sqlite" {
		return "julianday(" + expr + ")"
	}
	return expr
}

// Use the same ID order as the audit log. Each lookup is scoped by the
// indexed key ID and owner, even for keys that have no retained events.
func (rules MCPKeyAlertRules) query(keys *gorm.DB, now time.Time, filter string) *gorm.DB {
	since := now.Add(-time.Duration(rules.Hours) * time.Hour)
	events := func() *gorm.DB {
		return keys.Session(&gorm.Session{NewDB: true}).Model(&model.MCPCall{}).
			Where("key_id = k.id AND user_id = k.user_id AND source = ?", "key").
			Where("created_at > ? AND created_at <= ?", since, now)
	}
	lastOther := events().Select("COALESCE(MAX(id), 0)").Where("outcome <> ?", "failed")
	failures := events().Select("COUNT(*)").Where("outcome = ? AND id > (?)", "failed", lastOther)
	limits := events().Select("COUNT(*)").Where("outcome = ?", "throttled")
	latestFailure := events().Select("COALESCE(MAX(id), 0)").Where("outcome = ?", "failed")
	latestLimit := events().Select("COALESCE(MAX(id), 0)").Where("outcome = ?", "throttled")
	param := keyTimeExpr(keys, "?")
	idle := keyTimeExpr(keys, "COALESCE(k.last_used_at, k.created_at)") + " <= " + param
	expiry := keyTimeExpr(keys, "k.expires_at")
	base := func() *gorm.DB { return keys.Session(&gorm.Session{NewDB: true}) }
	metrics := base().Table("(?) AS k", keys).Select(
		"k.*, (?) AS latest_failure, (?) AS latest_limit, (?) AS failures, (?) AS throttles, CASE WHEN "+idle+" THEN 1 ELSE 0 END AS idle, "+
			"CASE WHEN "+expiry+" > "+param+" AND "+expiry+" <= "+param+" THEN 1 ELSE 0 END AS expiring",
		latestFailure, latestLimit, failures, limits, now.AddDate(0, 0, -rules.IdleDays), now, now.AddDate(0, 0, rules.ExpiryDays))

	// Include the previous revision even when key or rule edits invalidated
	// the marks, so the next write can compare-and-swap the existing row.
	reviews := base().Model(&model.MCPAlertReview{})
	valid := "a.rules_revision = ? AND a.key_revision = m.revision AND "
	checked := base().Table("(?) AS m", metrics).
		Joins("LEFT JOIN (?) AS a ON a.key_id = m.id AND a.user_id = m.user_id", reviews).
		Select("m.*, COALESCE(a.revision,0) AS review_revision, "+
			"CASE WHEN "+valid+"a.failure_event = m.latest_failure AND m.latest_failure > 0 THEN 1 ELSE 0 END AS done_failures, "+
			"CASE WHEN "+valid+"a.throttle_event = m.latest_limit AND m.latest_limit > 0 THEN 1 ELSE 0 END AS done_throttles, "+
			"CASE WHEN "+valid+"a.idle AND (m.last_used_at IS NULL OR m.last_used_at <= a.reviewed_at) THEN 1 ELSE 0 END AS done_idle, "+
			"CASE WHEN "+valid+"a.expiring THEN 1 ELSE 0 END AS done_expiring",
			rules.Revision, rules.Revision, rules.Revision, rules.Revision)
	result := base().Table("(?) AS monitored", checked)
	if filter == "" {
		return result
	}
	var predicates []string
	var args []any
	for _, kind := range alertKinds {
		if slices.Contains(rules.Disabled, kind) || (filter != "any" && filter != "pending" && filter != "handled" && filter != kind) {
			continue
		}
		condition := kind + " = 1"
		switch kind {
		case "failures":
			condition = "failures >= ?"
			args = append(args, rules.Failures)
		case "throttles":
			condition = "throttles >= ?"
			args = append(args, rules.Throttles)
		}
		if filter == "pending" || filter == "handled" {
			status := "0"
			if filter == "handled" {
				status = "1"
			}
			condition += " AND done_" + kind + " = " + status
		}
		predicates = append(predicates, "("+condition+")")
	}
	if len(predicates) == 0 {
		return result.Where("1=0")
	}
	return result.Where(strings.Join(predicates, " OR "), args...)
}

var alertKinds = []string{"failures", "throttles", "idle", "expiring"}

func (rules MCPKeyAlertRules) visible(a MCPKeyAlerts) *MCPKeyAlerts {
	if a.Failures < rules.Failures || slices.Contains(rules.Disabled, "failures") {
		a.Failures = 0
	}
	if a.Throttles < rules.Throttles || slices.Contains(rules.Disabled, "throttles") {
		a.Throttles = 0
	}
	if slices.Contains(rules.Disabled, "idle") {
		a.Idle = false
	}
	if slices.Contains(rules.Disabled, "expiring") {
		a.Expiring = false
	}
	if a == (MCPKeyAlerts{}) {
		return nil
	}
	return &a
}
