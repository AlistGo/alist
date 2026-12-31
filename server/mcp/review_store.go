package mcp

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	log "github.com/sirupsen/logrus"
)

// Keep the public tool response separate from the durable execution snapshot.
// The latter includes private mount IDs, policy and source version information.
type reviewSnapshot struct {
	Operation string
	Revision  uint
	Policy    string
	Items     []PlanItem
	Versions  [][2]planVersion
	Bytes     int64
	Relay     bool
}

var errUnreadable = errors.New("cannot open MCP review")

func reviewCipher() (cipher.AEAD, error) { return storageCipher("alist/mcp/reviews/v1") }
func storageCipher(purpose string) (cipher.AEAD, error) {
	secret := conf.Conf.JwtSecret
	if secret == "" {
		return nil, errUnreadable
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, purpose, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func binding(r model.MCPReview, field string) []byte {
	// Expiry and interruption are metadata-only transitions. In particular,
	// a decided snapshot must not be reinterpreted as a pending approval.
	pending := r.State == "pending" || r.State == "expired"
	return []byte(fmt.Sprintf("v1/%s/%d/%d/%s/%d/%d/%t", field, r.UserID, r.KeyID, r.ID, r.CreatedMS, r.ExpiresMS, pending))
}

func sealReview(p Plan) (model.MCPReview, error) {
	row := model.MCPReview{ID: p.ID, UserID: p.owner, KeyID: p.KeyID, State: p.State, CreatedMS: p.Created.UnixMilli(), ExpiresMS: p.Expires.UnixMilli()}
	c, err := reviewCipher()
	if err != nil {
		return row, err
	}
	snapshot := reviewSnapshot{Operation: p.Operation, Revision: p.revision, Policy: p.policyJSON, Items: p.Items, Bytes: p.Bytes, Relay: p.Relay}
	for _, item := range p.Items {
		snapshot.Versions = append(snapshot.Versions, [2]planVersion{item.from, item.to})
	}
	payload, err := json.Marshal(snapshot)
	if err != nil {
		return row, err
	}
	row.Payload = c.Seal(nil, nil, payload, binding(row, "plan"))
	if p.State == "pending" && !p.Relay && p.Operation == "" {
		row.Draft = c.Seal(nil, nil, []byte(p.Text), binding(row, "draft"))
	}
	return row, nil
}

func openReview(row model.MCPReview) (Plan, error) {
	return decodeReview(row, true)
}

func decodeReview(row model.MCPReview, includeDraft bool) (Plan, error) {
	p := Plan{ID: row.ID, owner: row.UserID, KeyID: row.KeyID, State: row.State, Created: time.UnixMilli(row.CreatedMS).UTC(), Expires: time.UnixMilli(row.ExpiresMS).UTC()}
	if p.State == "pending" && !time.Now().Before(p.Expires) {
		p.State = "expired"
	}
	c, err := reviewCipher()
	if err != nil {
		return p, err
	}
	data, err := c.Open(nil, nil, row.Payload, binding(row, "plan"))
	var snapshot reviewSnapshot
	if err != nil || json.Unmarshal(data, &snapshot) != nil || len(snapshot.Items) == 0 || len(snapshot.Items) != len(snapshot.Versions) {
		return p, errUnreadable
	}
	if snapshot.Operation != "" {
		if (!isOrganization(snapshot.Operation) && snapshot.Operation != "mkdir") || snapshot.Relay || len(row.Draft) > 0 {
			return p, errUnreadable
		}
		p.Operation = snapshot.Operation
	}
	if includeDraft && p.State == "pending" && !snapshot.Relay && snapshot.Operation == "" {
		text, err := c.Open(nil, nil, row.Draft, binding(row, "draft"))
		if err != nil || len(text) == 0 || int64(len(text)) != snapshot.Bytes {
			return p, errUnreadable
		}
		p.Text = string(text)
	}
	p.revision = snapshot.Revision
	p.Items, p.Bytes, p.Relay, p.policyJSON = snapshot.Items, snapshot.Bytes, snapshot.Relay, snapshot.Policy
	for i, v := range snapshot.Versions {
		item := &p.Items[i]
		item.from, item.to = v[0], v[1]
		if p.State == "interrupted" {
			switch item.State {
			case "running":
				item.State = "interrupted"
			case "ready":
				item.State = "cancelled"
			}
		}
	}
	return p, nil
}

func savePlan(p Plan) error {
	row, err := sealReview(p)
	if err != nil {
		return err
	}
	return db.InsertMCPReview(&row, p.revision)
}

func advancePlan(p Plan, previous string) error {
	row, err := sealReview(p)
	if err != nil {
		return err
	}
	return db.AdvanceMCPReview(&row, previous)
}

// TaskSummary deliberately excludes paths, rule values and text. Decisions
// still require the full per-key review and its existing authorization checks.
type TaskSummary struct {
	ID        string    `json:"task_id"`
	KeyID     uint      `json:"key_id"`
	State     string    `json:"state"`
	Operation string    `json:"operation,omitempty"`
	Created   time.Time `json:"created_at"`
	Expires   time.Time `json:"expires_at"`
	Total     int       `json:"total"`
	Succeeded int       `json:"succeeded"`
}

func ListTasks(owner uint) ([]TaskSummary, error) {
	rows, err := db.MCPTaskRows(owner)
	if err != nil {
		return nil, err
	}
	out := make([]TaskSummary, 0, len(rows))
	for _, row := range rows {
		p, err := decodeReview(row, false)
		s := TaskSummary{ID: p.ID, KeyID: p.KeyID, State: p.State, Created: p.Created, Expires: p.Expires}
		if err != nil {
			s.State = "unreadable"
		} else {
			s.Operation = p.Operation
			if s.Operation == "" {
				s.Operation = "text"
				if p.Relay {
					s.Operation = "copy"
				}
			}
			s.Total = len(p.Items)
			for _, item := range p.Items {
				if item.State == "succeeded" {
					s.Succeeded++
				}
			}
		}
		out = append(out, s)
	}
	return out, nil
}

func ListPlans(owner, key uint) ([]Plan, error) {
	return ListPlansForTask(owner, key, "")
}

func ListPlansForTask(owner, key uint, taskID string) ([]Plan, error) {
	rows, err := db.MCPReviews(owner, key, taskID)
	if err != nil {
		return nil, err
	}
	out := make([]Plan, 0, len(rows))
	for _, row := range rows {
		p, err := openReview(row)
		if err != nil {
			p.State = "unreadable"
			p.Items = []PlanItem{}
		}
		out = append(out, p)
	}
	return out, nil
}

func getPlan(owner, key uint, id string) (Plan, bool) {
	if id == "" {
		return Plan{}, false
	}
	rows, err := db.MCPReviews(owner, key, id)
	if err != nil || len(rows) != 1 {
		return Plan{}, false
	}
	p, err := openReview(rows[0])
	return p, err == nil
}

// Only call on HTTP server startup. A crashed upload might have committed
// remotely, so never replay it automatically.
func StartReviewStore(ctx context.Context) error {
	if err := db.InterruptMCPReviews(); err != nil {
		return err
	}
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if db.PruneMCPActivity() != nil {
					log.Warn("MCP activity cleanup failed")
				}
				if db.PruneMCPCalls() != nil {
					log.Warn("MCP call cleanup failed")
				}
				if db.PruneMCPReviews() != nil {
					log.Warn("MCP review cleanup failed")
				}
			}
		}
	}()
	return nil
}
