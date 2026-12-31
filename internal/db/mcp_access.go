package db

import (
	"errors"
	"slices"

	"github.com/alist-org/alist/v3/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type accessIndex map[string]map[uint]model.MCPAccessRule

func accessRules(users []uint, roles []int) (accessIndex, error) {
	var rows []model.MCPAccessRule
	q := db.Where("kind = ?", "site")
	if len(users) > 0 {
		q = q.Or("kind = ? AND subject_id IN ?", "user", users)
	}
	if len(roles) > 0 {
		q = q.Or("kind = ? AND subject_id IN ?", "role", roles)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	idx := accessIndex{"site": {}, "user": {}, "role": {}}
	for _, r := range rows {
		idx[r.Kind][r.SubjectID] = r
	}
	return idx, nil
}

func (idx accessIndex) rule(kind string, id uint) model.MCPAccessRule {
	if r, ok := idx[kind][id]; ok {
		return r
	}
	return model.MCPAccessRule{Kind: kind, SubjectID: id, Mode: model.MCPInherit, Operations: []string{}}
}

func (idx accessIndex) inherited(kind string, roles []int) model.MCPAccess {
	a := model.DefaultMCPAccess()
	if kind != "site" {
		a.Intersect(idx.rule("site", 0))
	}
	for _, id := range roles {
		a.Intersect(idx.rule("role", uint(id)))
	}
	return a
}

// No policy cache. Callers supply the current account and its role IDs.
func MCPAccessFor(u *model.User) (model.MCPAccess, error) {
	idx, err := accessRules([]uint{u.ID}, u.Role)
	if err != nil {
		return model.MCPAccess{}, err
	}
	a := idx.inherited("user", u.Role)
	a.Intersect(idx.rule("user", u.ID))
	return a, nil
}

type MCPAccessSubject struct {
	Name      string              `json:"name"`
	Rule      model.MCPAccessRule `json:"rule"`
	Inherited model.MCPAccess     `json:"inherited"`
	Effective model.MCPAccess     `json:"effective"`
}

// Only project names and role membership, never password or storage fields.
func ListMCPAccess(kind, name string, before uint) ([]MCPAccessSubject, uint, error) {
	type subject struct {
		id    uint
		name  string
		roles []int
	}
	var subjects []subject
	var users []uint
	var roles []int
	q := db.Order("id DESC").Limit(AdminKeyPageSize + 1)
	if before > 0 {
		q = q.Where("id < ?", before)
	}
	switch kind {
	case "site":
		subjects = append(subjects, subject{})
	case "user":
		var rows []model.User
		if name != "" {
			q = q.Where("username = ?", name)
		}
		if err := q.Select("id", "username", "role").Find(&rows).Error; err != nil {
			return nil, 0, err
		}
		for _, u := range rows {
			subjects = append(subjects, subject{u.ID, u.Username, u.Role})
			users = append(users, u.ID)
			roles = append(roles, u.Role...)
		}
	case "role":
		var rows []model.Role
		if name != "" {
			q = q.Where("name = ?", name)
		}
		if err := q.Select("id", "name").Find(&rows).Error; err != nil {
			return nil, 0, err
		}
		for _, r := range rows {
			subjects = append(subjects, subject{r.ID, r.Name, nil})
			roles = append(roles, int(r.ID))
		}
	default:
		return nil, 0, gorm.ErrInvalidData
	}
	var next uint
	if len(subjects) > AdminKeyPageSize {
		subjects = subjects[:AdminKeyPageSize]
		next = subjects[len(subjects)-1].id
	}
	slices.Sort(roles)
	idx, err := accessRules(users, slices.Compact(roles))
	if err != nil {
		return nil, 0, err
	}
	out := make([]MCPAccessSubject, 0, len(subjects))
	for _, s := range subjects {
		r := idx.rule(kind, s.id)
		inherited := idx.inherited(kind, s.roles)
		effective := inherited
		effective.Operations = slices.Clone(inherited.Operations)
		effective.Intersect(r)
		out = append(out, MCPAccessSubject{s.name, r, inherited, effective})
	}
	return out, next, nil
}

var ErrMCPAccessChanged = errors.New("MCP access rule changed")
var ErrMCPAccessDenied = errors.New("MCP access restricted by policy")

func SaveMCPAccess(rule model.MCPAccessRule, updateQuota bool) error {
	if !rule.Valid() {
		return gorm.ErrInvalidData
	}
	return db.Transaction(func(tx *gorm.DB) error {
		lock := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Where("id = ?", rule.SubjectID)
		switch rule.Kind {
		case "site":
			if rule.SubjectID != 0 {
				return gorm.ErrInvalidData
			}
		case "user":
			if err := lock.Take(&model.User{}).Error; err != nil {
				return err
			}
		case "role":
			if err := lock.Take(&model.Role{}).Error; err != nil {
				return err
			}
		default:
			return gorm.ErrInvalidData
		}
		// Retain an explicit inherit revision to reject stale edits after reset.
		prev := rule.Revision
		rule.Revision++
		var result *gorm.DB
		if prev == 0 {
			result = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rule)
		} else {
			fields := []string{"Mode", "Operations", "Revision"}
			// Older clients omit quota. Preserve the existing limits in that case.
			if updateQuota {
				fields = append(fields, "quota_per_minute", "quota_per_day")
			}
			result = tx.Model(&model.MCPAccessRule{}).
				Where("kind = ? AND subject_id = ? AND revision = ?", rule.Kind, rule.SubjectID, prev).
				Select(fields).Updates(&rule)
		}
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrMCPAccessChanged
		}
		return nil
	})
}
