//go:build cgo

package guangyapan_open

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	gy "github.com/okatu-loli/go-guangyapan-open"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestRefreshSurvivesRestart(t *testing.T) {
	conn, err := gorm.Open(sqlite.Open("file:gy-open?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	prev := conf.Conf
	conf.Conf = conf.DefaultConfig()
	db.Init(conn)
	t.Cleanup(func() { db.Close(); conf.Conf = prev })
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth/token":
			calls.Add(1)
			fmt.Fprint(w, `{"access_token":"fresh","refresh_token":"rotated","expires_in":7200}`)
		case "/openapi/v1/user/get_user_info":
			if r.Header.Get("Authorization") != "Bearer fresh" {
				t.Error("stale credentials")
			}
			fmt.Fprint(w, `{"code":0,"data":{"userId":"u","vipStatus":2}}`)
		default:
			t.Error("unexpected route")
		}
	}))
	t.Cleanup(server.Close)
	d := &GuangYaPanOpen{Storage: model.Storage{MountPath: "/test", Driver: "GuangYaPan Open"}, Addition: Addition{ClientID: "app", RefreshToken: "initial"}}
	if err := db.CreateStorage(&d.Storage); err != nil {
		t.Fatal(err)
	}
	opts := []gy.Option{gy.WithEndpoints(server.URL, server.URL, ""), gy.WithoutRateLimit()}
	if err := d.initClient(t.Context(), opts...); err != nil {
		t.Fatal(err)
	}
	stored, err := db.GetStorageById(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	restored := &GuangYaPanOpen{Storage: *stored}
	if err := json.Unmarshal([]byte(stored.Addition), restored.GetAddition()); err != nil {
		t.Fatal(err)
	}
	if restored.RefreshToken != "rotated" || restored.ExpiresAt <= time.Now().Unix() {
		t.Fatal("rotation was not saved")
	}
	if err := restored.initClient(t.Context(), opts...); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("unexpected refresh on restart")
	}
}
