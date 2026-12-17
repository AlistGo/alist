package middlewares

import (
	"net/http"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
)

func StoragesLoaded(c *gin.Context) {
	ready := conf.StoragesReady()
	select {
	case <-ready:
		c.Next()
	default:
		// A mount can call Statfs as soon as /ping responds. Returning a
		// JSON loading message here makes rclone cache a fake disk size.
		if c.Request.Method == "PROPFIND" {
			waitForDAV(c, ready, time.Minute)
			return
		}
		if utils.SliceContains([]string{"", "/", "/favicon.ico"}, c.Request.URL.Path) {
			c.Next()
			return
		}
		paths := []string{"/assets", "/images", "/streamer", "/static"}
		for _, path := range paths {
			if strings.HasPrefix(c.Request.URL.Path, path) {
				c.Next()
				return
			}
		}
		common.ErrorStrResp(c, "Loading storage, please wait", 500)
		c.Abort()
	}
}

func waitForDAV(c *gin.Context, ready <-chan struct{}, limit time.Duration) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-ready:
		c.Next()
	case <-c.Request.Context().Done():
		c.Abort()
	case <-timer.C:
		c.Header("Retry-After", "2")
		c.AbortWithStatus(http.StatusServiceUnavailable)
	}
}
