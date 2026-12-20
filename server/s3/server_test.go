package s3

import (
	"context"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TestNewServerRequiresCredentials ensures S3 refuses to start without both
// credentials configured, instead of silently serving anonymous access.
func TestNewServerRequiresCredentials(t *testing.T) {
	conf.Conf = conf.DefaultConfig()
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := database.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db.Init(database)

	if _, err := NewServer(context.Background()); err == nil {
		t.Fatal("NewServer must fail when no S3 credentials are configured")
	} else if !strings.Contains(err.Error(), "must both be configured") {
		t.Fatalf("unexpected error: %v", err)
	}

	// Only one of the two keys is not enough either.
	if err := op.SaveSettingItem(&model.SettingItem{Key: conf.S3AccessKeyId, Value: "only-access-key"}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewServer(context.Background()); err == nil {
		t.Fatal("NewServer must fail when the secret access key is missing")
	}

	if err := op.SaveSettingItem(&model.SettingItem{Key: conf.S3SecretAccessKey, Value: "secret"}); err != nil {
		t.Fatal(err)
	}
	h, err := NewServer(context.Background())
	if err != nil {
		t.Fatalf("NewServer with both credentials configured: %v", err)
	}
	if h == nil {
		t.Fatal("NewServer returned a nil handler")
	}
}
