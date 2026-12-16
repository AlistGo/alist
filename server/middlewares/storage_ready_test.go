package middlewares

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/gin-gonic/gin"
)

func TestDAVWaitsForStorageOnStartupAndReload(t *testing.T) {
	defer conf.FinishStorageLoad()
	for range 2 {
		conf.BeginStorageLoad()
		ready := conf.StoragesReady()
		select {
		case <-ready:
			t.Fatal("storages unexpectedly ready")
		default:
		}
		entered := make(chan struct{})
		r := gin.New()
		r.Use(func(c *gin.Context) {
			if c.Request.Method == "PROPFIND" {
				close(entered)
			}
			c.Next()
		}, StoragesLoaded)
		r.Handle("PROPFIND", "/alist/dav/bd/", func(c *gin.Context) { c.Status(http.StatusMultiStatus) })
		r.GET("/api/public/settings", func(c *gin.Context) { c.Status(http.StatusNoContent) })
		api := httptest.NewRecorder()
		r.ServeHTTP(api, httptest.NewRequest("GET", "/api/public/settings", nil))
		if !strings.Contains(api.Body.String(), "Loading storage") {
			t.Fatal("API loading response changed")
		}
		res := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.ServeHTTP(res, httptest.NewRequest("PROPFIND", "/alist/dav/bd/", nil))
		}()
		<-entered
		select {
		case <-done:
			t.Fatal("PROPFIND returned before storage initialization")
		case <-time.After(20 * time.Millisecond):
		}
		conf.FinishStorageLoad()
		select {
		case <-done:
			if res.Code != http.StatusMultiStatus {
				t.Fatalf("DAV status=%d", res.Code)
			}
		case <-time.After(time.Second):
			t.Fatal("storage ready did not release PROPFIND")
		}
		api = httptest.NewRecorder()
		r.ServeHTTP(api, httptest.NewRequest("GET", "/api/public/settings", nil))
		if api.Code != http.StatusNoContent {
			t.Fatalf("API status=%d", api.Code)
		}
	}
}

func TestDAVWaitTimeoutAndCancellation(t *testing.T) {
	for _, cancelRequest := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		if cancelRequest {
			cancel()
		}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("PROPFIND", "/dav/bd/", nil).WithContext(ctx)
		waitForDAV(c, make(chan struct{}), time.Millisecond)
		cancel()
		if !c.IsAborted() {
			t.Fatal("request continued without storage")
		}
		if !cancelRequest && (rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "") {
			t.Fatal("missing retry response")
		}
		if cancelRequest && c.Writer.Written() {
			t.Fatal("write after cancellation")
		}
	}
}
