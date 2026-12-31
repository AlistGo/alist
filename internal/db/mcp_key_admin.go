package db

import (
	"context"
	"sort"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"gorm.io/gorm"
)

const AdminKeyPageSize = 20

// Keep this projection separate from personal key details. Even a site-wide
// search never fetches the credential hash, folder policy or user profile.
type AdminMCPKey struct {
	ID            uint            `json:"id"`
	UserID        uint            `json:"user_id"`
	Username      string          `json:"username" gorm:"-"`
	Label         string          `json:"label"`
	PolicyVersion int             `json:"policy_version"`
	Revision      uint            `json:"revision"`
	Paused        bool            `json:"paused"`
	State         string          `json:"state" gorm:"-"`
	PolicyBlocked bool            `json:"policy_blocked,omitempty" gorm:"-"`
	CreatedAt     time.Time       `json:"created_at"`
	ExpiresAt     *time.Time      `json:"expires_at"`
	LastCallAt    *time.Time      `json:"last_call_at"`
	Signals       MCPKeyAlerts    `json:"-" gorm:"embedded"`
	Alerts        *MCPKeyAlerts   `json:"alerts,omitempty" gorm:"-"`
	ReviewSignals MCPAlertSignals `json:"-" gorm:"embedded"`
	Review        *MCPAlertStatus `json:"review,omitempty" gorm:"-"`
}

func ListAdminMCPKeys(ctx context.Context, rules MCPKeyAlertRules, username, state, alert string, before uint) ([]AdminMCPKey, uint, error) {
	now := time.Now().UTC()
	if alert != "" {
		if state != "" && state != "active" {
			return []AdminMCPKey{}, 0, nil
		}
		state = "active"
	}
	tx := db.WithContext(ctx)
	owners := tx.Model(&model.User{}).Select("id")
	if username != "" {
		owners = owners.Where("username = ?", username)
	}
	if state != "" {
		owners = owners.Where("disabled = ?", state == "disabled")
	}
	q := adminKeyProjection(tx).
		Where("user_id IN (?)", owners)
	expiry, param := keyTimeExpr(tx, "expires_at"), keyTimeExpr(tx, "?")
	switch state {
	case "expired":
		q = q.Where(expiry+" <= "+param, now)
	case "active", "paused":
		q = q.Where("paused = ?", state == "paused").Where("expires_at IS NULL OR "+expiry+" > "+param, now)
	}
	if before != 0 {
		q = q.Where("id < ?", before)
	}
	// A normal list only needs event counts for the current page.
	if alert == "" {
		q = q.Order("id DESC").Limit(AdminKeyPageSize + 1)
	}
	q = rules.query(q, now, alert)
	rows := make([]AdminMCPKey, 0, AdminKeyPageSize+1)
	if err := q.Order("id DESC").Limit(AdminKeyPageSize + 1).Find(&rows).Error; err != nil || len(rows) == 0 {
		return rows, 0, err
	}
	var next uint
	if len(rows) > AdminKeyPageSize {
		rows = rows[:AdminKeyPageSize]
		next = rows[len(rows)-1].ID
	}
	ids := make([]uint, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.UserID)
	}
	var users []model.User
	if err := tx.Select("id", "username", "disabled", "role").Where("id IN ?", ids).Find(&users).Error; err != nil {
		return nil, 0, err
	}
	byID := make(map[uint]*model.User, len(users))
	var roles []int
	for i := range users {
		byID[users[i].ID] = &users[i]
		roles = append(roles, users[i].Role...)
	}
	idx, err := accessRules(ids, roles)
	if err != nil {
		return nil, 0, err
	}
	out := rows[:0]
	for _, row := range rows {
		if owner := byID[row.UserID]; owner != nil {
			row.Username = owner.Username
			a := idx.inherited("user", owner.Role)
			a.Intersect(idx.rule("user", owner.ID))
			row.PolicyBlocked = !a.Allows(row.PolicyVersion)
			switch {
			case owner.Disabled:
				row.State = "disabled"
			case row.ExpiresAt != nil && !row.ExpiresAt.After(now):
				row.State = "expired"
			case row.Paused:
				row.State = "paused"
			default:
				row.State = "active"
				row.setAlerts(rules)
			}
			if alert != "" && row.Alerts == nil {
				continue
			}
			out = append(out, row)
		}
	}
	return out, next, nil
}

type MCPKeySelection struct {
	ID       uint  `json:"id"`
	UserID   uint  `json:"user_id"`
	Revision *uint `json:"revision"`
}

// Lock keys in a consistent order. If any selected row changed, roll back
// the whole batch, including review cleanup for previously processed keys.
func RevokeSelectedMCPKeys(keys []MCPKeySelection) error {
	sort.Slice(keys, func(i, j int) bool { return keys[i].ID < keys[j].ID })
	return db.Transaction(func(tx *gorm.DB) error {
		for _, key := range keys {
			if key.Revision == nil {
				return gorm.ErrInvalidData
			}
			if err := revokeMCPKey(tx, key.UserID, key.ID, key.Revision); err != nil {
				return err
			}
		}
		return nil
	})
}
