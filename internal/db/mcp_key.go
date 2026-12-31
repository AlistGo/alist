package db

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"gorm.io/gorm"
)

func hashMCPKey(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func CreateMCPKey(key *model.MCPKey) (string, error) {
	token, err := newMCPSecret(key)
	if err != nil {
		return "", err
	}
	if err := db.Create(key).Error; err != nil {
		return "", err
	}
	return token, nil
}

func newMCPSecret(key *model.MCPKey) (string, error) {
	var secret [32]byte
	rand.Read(secret[:])
	token := model.MCPKeyPrefix + base64.RawURLEncoding.EncodeToString(secret[:])
	switch key.PolicyVersion {
	case 0:
		key.Hash = hashMCPKey(token)
	case 1:
		// Use a separate domain so older binaries cannot accept a restricted
		// credential as a role-inheriting key after a rollback.
		token = model.ScopedMCPKeyPrefix + base64.RawURLEncoding.EncodeToString(secret[:])
		key.Hash = hashMCPKey("scoped-v1\x00" + token)
	default:
		return "", gorm.ErrInvalidData
	}
	return token, nil
}

// Keep at most one predecessor, and never carry it across a policy change.
func RotateMCPKey(owner, id, rev uint, grace bool) (string, error) {
	var token string
	err := db.Transaction(func(tx *gorm.DB) error {
		var key model.MCPKey
		if err := tx.Where("id = ? AND user_id = ? AND revision = ? AND paused = ?", id, owner, rev, false).Take(&key).Error; err != nil {
			return err
		}
		now := time.Now().UTC()
		if key.ExpiresAt != nil && !key.ExpiresAt.After(now) {
			return gorm.ErrRecordNotFound
		}
		values := map[string]any{"revision": gorm.Expr("revision + 1"), "previous_hash": "", "previous_until": nil}
		if grace {
			until := now.Add(10 * time.Minute)
			if key.ExpiresAt != nil && key.ExpiresAt.Before(until) {
				until = *key.ExpiresAt
			}
			values["previous_hash"], values["previous_until"] = key.Hash, until
		}
		var err error
		token, err = newMCPSecret(&key)
		if err != nil {
			return err
		}
		values["hash"] = key.Hash
		r := tx.Model(&model.MCPKey{}).Where("id = ? AND user_id = ? AND revision = ?", id, owner, rev).Updates(values)
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return tx.Where("user_id = ? AND key_id = ? AND state = ?", owner, id, "pending").Delete(&model.MCPReview{}).Error
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

func ListMCPKeys(userID uint) ([]model.MCPKey, error) {
	var keys []model.MCPKey
	err := db.Omit("Hash", "PreviousHash").Where("user_id = ?", userID).Order("id DESC").Find(&keys).Error
	return keys, err
}

func RevokeMCPKey(userID, id uint) error {
	return db.Transaction(func(tx *gorm.DB) error {
		return revokeMCPKey(tx, userID, id, nil)
	})
}

func revokeMCPKey(tx *gorm.DB, userID, id uint, revision *uint) error {
	q := tx.Where("user_id = ?", userID)
	if revision != nil {
		q = q.Where("revision = ?", *revision)
	}
	result := q.Delete(&model.MCPKey{}, id)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	if err := tx.Where("user_id = ? AND key_id = ?", userID, id).Delete(&model.MCPAlertReview{}).Error; err != nil {
		return err
	}
	return tx.Where("user_id = ? AND key_id = ?", userID, id).Delete(&model.MCPReview{}).Error
}

// ResolveMCPKey deliberately avoids the user and token caches so revocations,
// disabled accounts and role assignments take effect on the next request.
func ResolveMCPKey(token string) (*model.User, error) {
	// Legacy callers only receive a user and cannot enforce a key policy.
	if strings.HasPrefix(token, model.ScopedMCPKeyPrefix) {
		return nil, gorm.ErrRecordNotFound
	}
	grant, err := ResolveMCPGrant(token)
	if err != nil {
		return nil, err
	}
	return grant.User, nil
}

type MCPGrant struct {
	User   *model.User
	Key    *model.MCPKey
	Access model.MCPAccess
}

func ResolveMCPGrant(token string) (*MCPGrant, error) {
	var key model.MCPKey
	version := 0
	if strings.HasPrefix(token, model.ScopedMCPKeyPrefix) {
		version = 1
		token = "scoped-v1\x00" + token
	}
	digest := hashMCPKey(token)
	if err := db.Omit("Hash").Where("(hash = ? OR previous_hash = ?) AND policy_version = ?", digest, digest, version).Take(&key).Error; err != nil {
		return nil, err
	}
	if digest == key.PreviousHash && (key.PreviousUntil == nil || !key.PreviousUntil.After(time.Now())) {
		return nil, gorm.ErrRecordNotFound
	}
	return resolveCurrentGrant(key)
}

func ResolveMCPDelegation(owner, id, rev uint) (*MCPGrant, error) {
	key, err := ActiveScopedKey(owner, id)
	if err != nil || key.Revision != rev {
		return nil, gorm.ErrRecordNotFound
	}
	return resolveCurrentGrant(*key)
}

func resolveCurrentGrant(key model.MCPKey) (*MCPGrant, error) {
	if key.Paused || (key.ExpiresAt != nil && !key.ExpiresAt.After(time.Now())) {
		return nil, gorm.ErrRecordNotFound
	}
	user, err := GetUserById(key.UserID)
	if err != nil {
		return nil, err
	}
	if user.Disabled || user.IsGuest() {
		return nil, gorm.ErrRecordNotFound
	}
	access, err := MCPAccessFor(user)
	if err != nil || !access.Allows(key.PolicyVersion) {
		return nil, ErrMCPAccessDenied
	}
	updated := db.Model(&key).Where("revision = ? AND paused = ?", key.Revision, false).UpdateColumn("last_used_at", time.Now().UTC())
	if updated.Error != nil {
		return nil, updated.Error
	}
	if updated.RowsAffected != 1 {
		var n int64
		if db.Model(&key).Where("id = ? AND revision = ? AND paused = ?", key.ID, key.Revision, false).Count(&n).Error != nil || n != 1 {
			return nil, gorm.ErrRecordNotFound
		}
	}
	return &MCPGrant{User: user, Key: &key, Access: access}, nil
}

func RecordMCPCall(key *model.MCPKey) error {
	now := time.Now().UTC()
	result := db.Model(&model.MCPKey{}).Where("id = ? AND user_id = ? AND paused = ? AND revision = ?", key.ID, key.UserID, false, key.Revision).
		Where("expires_at IS NULL OR expires_at > ?", now).UpdateColumn("last_call_at", now)
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// ActiveScopedKey checks a pending approval without refreshing authentication telemetry.
func ActiveScopedKey(owner, id uint) (*model.MCPKey, error) {
	var key model.MCPKey
	err := db.Omit("Hash").Where("id = ? AND user_id = ? AND policy_version = 1 AND paused = ?", id, owner, false).
		Where("expires_at IS NULL OR expires_at > ?", time.Now().UTC()).Take(&key).Error
	return &key, err
}

func UpdateMCPKey(key *model.MCPKey, stateOnly bool) error {
	values := map[string]any{"revision": gorm.Expr("revision + 1"), "previous_hash": "", "previous_until": nil}
	if stateOnly {
		values["paused"] = key.Paused
	} else {
		values["label"], values["expires_at"], values["policy_json"] = key.Label, key.ExpiresAt, key.PolicyJSON
	}
	return db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&model.MCPKey{}).Where("user_id = ? AND id = ? AND policy_version = ? AND revision = ?", key.UserID, key.ID, key.PolicyVersion, key.Revision).Updates(values)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		// A stale preview must never become actionable again after resuming a key.
		return tx.Where("user_id = ? AND key_id = ? AND state = ?", key.UserID, key.ID, "pending").Delete(&model.MCPReview{}).Error
	})
}
