package db

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"gorm.io/gorm"
)

func hashMCPKey(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func CreateMCPKey(key *model.MCPKey) (string, error) {
	var secret [32]byte
	rand.Read(secret[:])
	token := model.MCPKeyPrefix + base64.RawURLEncoding.EncodeToString(secret[:])
	key.Hash = hashMCPKey(token)
	if err := db.Create(key).Error; err != nil {
		return "", err
	}
	return token, nil
}

func ListMCPKeys(userID uint) ([]model.MCPKey, error) {
	var keys []model.MCPKey
	err := db.Omit("Hash").Where("user_id = ?", userID).Order("id DESC").Find(&keys).Error
	return keys, err
}

func RevokeMCPKey(userID, id uint) error {
	result := db.Where("user_id = ?", userID).Delete(&model.MCPKey{}, id)
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

// ResolveMCPKey deliberately avoids the user and token caches so revocations,
// disabled accounts and role assignments take effect on the next request.
func ResolveMCPKey(token string) (*model.User, error) {
	var key model.MCPKey
	if err := db.Where("hash = ?", hashMCPKey(token)).Take(&key).Error; err != nil {
		return nil, err
	}
	if key.ExpiresAt != nil && !key.ExpiresAt.After(time.Now()) {
		return nil, gorm.ErrRecordNotFound
	}
	user, err := GetUserById(key.UserID)
	if err != nil {
		return nil, err
	}
	if user.Disabled || user.IsGuest() {
		return nil, gorm.ErrRecordNotFound
	}
	if err := db.Model(&key).UpdateColumn("last_used_at", time.Now().UTC()).Error; err != nil {
		return nil, err
	}
	return user, nil
}
