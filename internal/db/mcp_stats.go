package db

import (
	"context"
	"database/sql"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const mcpAuditLimit = 500

func RecordMCPEvent(event *model.MCPCall) error {
	return db.Transaction(func(tx *gorm.DB) error {
		// Write first for SQLite. Validate the owner before committing in case
		// the account disappeared while a remote tool was running.
		if err := tx.Create(event).Error; err != nil {
			return err
		}
		var owner model.User
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Take(&owner, event.UserID).Error; err != nil {
			return err
		}
		hour := model.MCPCallHour{HourStart: event.CreatedAt.UTC().Truncate(time.Hour).Unix(), UserID: event.UserID, Tool: event.Tool, Outcome: event.Outcome, Calls: 1}
		upsert := clause.OnConflict{
			Columns:   []clause.Column{{Name: "hour_start"}, {Name: "user_id"}, {Name: "tool"}, {Name: "outcome"}},
			DoUpdates: clause.Assignments(map[string]any{"calls": gorm.Expr("? + 1", clause.Column{Table: clause.CurrentTable, Name: "calls"})}),
		}
		if err := tx.Clauses(upsert).Create(&hour).Error; err != nil {
			return err
		}
		var cutoff []uint
		if err := tx.Model(&model.MCPCall{}).Where("user_id = ?", event.UserID).Order("id DESC").Offset(mcpAuditLimit).Limit(1).Pluck("id", &cutoff).Error; err != nil {
			return err
		}
		if len(cutoff) > 0 {
			return tx.Where("user_id = ? AND id <= ?", event.UserID, cutoff[0]).Delete(&model.MCPCall{}).Error
		}
		return nil
	})
}

func PruneMCPCalls() error {
	cutoff := time.Now().UTC().Add(-activityTTL)
	if err := db.Where("created_at <= ?", cutoff).Delete(&model.MCPCall{}).Error; err != nil {
		return err
	}
	return db.Where("hour_start < ?", cutoff.Truncate(time.Hour).Unix()).Delete(&model.MCPCallHour{}).Error
}

type MCPCounts struct {
	Total     int64 `json:"total"`
	Failed    int64 `json:"failed"`
	Denied    int64 `json:"denied"`
	Throttled int64 `json:"throttled"`
}

func (c *MCPCounts) add(outcome string, n int64) {
	c.Total += n
	switch outcome {
	case "failed":
		c.Failed += n
	case "denied":
		c.Denied += n
	case "throttled":
		c.Throttled += n
	}
}

type MCPBucket struct {
	Start time.Time `json:"start"`
	MCPCounts
}
type MCPUserRank struct {
	UserID   uint   `json:"user_id"`
	Username string `json:"username" gorm:"-"`
	Total    int64  `json:"total"`
}
type MCPToolRank struct {
	Tool  string `json:"tool"`
	Total int64  `json:"total"`
}
type MCPStats struct {
	MCPCounts
	AsOf  time.Time     `json:"as_of"`
	Trend []MCPBucket   `json:"trend"`
	Users []MCPUserRank `json:"users"`
	Tools []MCPToolRank `json:"tools"`
}

func mcpWindow(now time.Time, period string) (time.Time, time.Duration, int) {
	step, n := time.Hour, 24
	if period == "7d" {
		step, n = 24*time.Hour, 7
	}
	return now.UTC().Truncate(step).Add(-time.Duration(n-1) * step), step, n
}

// Select only current names, including for keys that have since been revoked.
func mcpUserNames(tx *gorm.DB, ids []uint) (map[uint]string, error) {
	names := make(map[uint]string, len(ids))
	if len(ids) == 0 {
		return names, nil
	}
	var users []model.User
	if err := tx.Select("id", "username").Where("id IN ?", ids).Find(&users).Error; err != nil {
		return nil, err
	}
	for _, u := range users {
		names[u.ID] = u.Username
	}
	return names, nil
}

func ReadMCPStats(ctx context.Context, period string) (MCPStats, error) {
	now := time.Now().UTC()
	start, step, n := mcpWindow(now, period)
	out := MCPStats{AsOf: now, Trend: make([]MCPBucket, n), Users: []MCPUserRank{}, Tools: []MCPToolRank{}}
	for i := range out.Trend {
		out.Trend[i].Start = start.Add(time.Duration(i) * step)
	}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		query := func() *gorm.DB {
			return tx.Model(&model.MCPCallHour{}).Where("hour_start >= ? AND hour_start <= ?", start.Unix(), now.Unix())
		}
		var rows []struct {
			HourStart int64
			Outcome   string
			Total     int64
		}
		if err := query().Select("hour_start, outcome, SUM(calls) AS total").Group("hour_start, outcome").Scan(&rows).Error; err != nil {
			return err
		}
		for _, r := range rows {
			i := (r.HourStart - start.Unix()) / int64(step/time.Second)
			out.Trend[i].add(r.Outcome, r.Total)
			out.add(r.Outcome, r.Total)
		}
		if err := query().Select("tool, SUM(calls) AS total").Group("tool").Order("total DESC, tool ASC").Scan(&out.Tools).Error; err != nil {
			return err
		}
		if err := query().Select("user_id, SUM(calls) AS total").Group("user_id").Order("total DESC, user_id ASC").Limit(10).Scan(&out.Users).Error; err != nil {
			return err
		}
		ids := make([]uint, len(out.Users))
		for i, r := range out.Users {
			ids[i] = r.UserID
		}
		names, err := mcpUserNames(tx, ids)
		if err != nil {
			return err
		}
		for i := range out.Users {
			out.Users[i].Username = names[out.Users[i].UserID]
		}
		return nil
	}, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	return out, err
}

type MCPAuditRow struct {
	model.MCPCall
	Username string `json:"username" gorm:"-"`
}
type MCPAuditFilter struct {
	Period, Username, Tool, Outcome, Source string
	Before, KeyID                           uint
}

func ReadMCPAudit(ctx context.Context, filter MCPAuditFilter) ([]MCPAuditRow, uint, error) {
	now := time.Now().UTC()
	start, _, _ := mcpWindow(now, filter.Period)
	tx := db.WithContext(ctx)
	q := tx.Model(&model.MCPCall{}).Where("created_at >= ? AND created_at <= ?", start, now)
	if filter.Before > 0 {
		q = q.Where("id < ?", filter.Before)
	}
	if filter.Source != "" {
		q = q.Where("source = ?", filter.Source)
	}
	if filter.KeyID != 0 {
		q = q.Where("key_id = ?", filter.KeyID)
	}
	if filter.Username != "" {
		q = q.Where("user_id IN (?)", tx.Model(&model.User{}).Select("id").Where("username = ?", filter.Username))
	}
	if filter.Tool != "" {
		q = q.Where("tool = ?", filter.Tool)
	}
	if filter.Outcome != "" {
		q = q.Where("outcome = ?", filter.Outcome)
	}
	rows := []MCPAuditRow{}
	if err := q.Order("id DESC").Limit(AdminKeyPageSize + 1).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	var next uint
	if len(rows) > AdminKeyPageSize {
		rows = rows[:AdminKeyPageSize]
		next = rows[len(rows)-1].ID
	}
	ids := make([]uint, len(rows))
	for i, r := range rows {
		ids[i] = r.UserID
	}
	names, err := mcpUserNames(tx, ids)
	if err != nil {
		return nil, 0, err
	}
	for i := range rows {
		rows[i].Username = names[rows[i].UserID]
	}
	return rows, next, nil
}
