package sign

import (
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/setting"
)

func SignArchive(data string) string {
	expire := setting.GetInt(conf.LinkExpiration, 0)
	if expire == 0 {
		return NotExpiredArchive(data)
	} else {
		return WithDurationArchive(data, time.Duration(expire)*time.Hour)
	}
}

func WithDurationArchive(data string, d time.Duration) string {
	return currentArchiveInstance().Sign(data, time.Now().Add(d).Unix())
}

func NotExpiredArchive(data string) string {
	return currentArchiveInstance().Sign(data, 0)
}

func VerifyArchive(data string, sign string) error {
	return currentArchiveInstance().Verify(data, sign)
}
