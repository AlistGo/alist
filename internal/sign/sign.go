package sign

import (
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/setting"
	"github.com/alist-org/alist/v3/pkg/sign"
)

// mu guards both the regular and the archive signer. Signers are rebuilt
// whenever the global token setting changes (see Reset).
var mu sync.RWMutex
var instance sign.Sign
var instanceArchive sign.Sign

func currentInstance() sign.Sign {
	mu.RLock()
	s := instance
	mu.RUnlock()
	if s != nil {
		return s
	}
	mu.Lock()
	defer mu.Unlock()
	if instance == nil {
		instance = sign.NewHMACSign([]byte(setting.GetStr(conf.Token)))
	}
	return instance
}

func currentArchiveInstance() sign.Sign {
	mu.RLock()
	s := instanceArchive
	mu.RUnlock()
	if s != nil {
		return s
	}
	mu.Lock()
	defer mu.Unlock()
	if instanceArchive == nil {
		instanceArchive = sign.NewHMACSign([]byte(setting.GetStr(conf.Token) + "-archive"))
	}
	return instanceArchive
}

func Sign(data string) string {
	expire := setting.GetInt(conf.LinkExpiration, 0)
	if expire == 0 {
		return NotExpired(data)
	} else {
		return WithDuration(data, time.Duration(expire)*time.Hour)
	}
}

func WithDuration(data string, d time.Duration) string {
	return currentInstance().Sign(data, time.Now().Add(d).Unix())
}

func NotExpired(data string) string {
	return currentInstance().Sign(data, 0)
}

func Verify(data string, sign string) error {
	return currentInstance().Verify(data, sign)
}

// Instance rebuilds the regular signer from the current token setting.
func Instance() {
	mu.Lock()
	defer mu.Unlock()
	instance = sign.NewHMACSign([]byte(setting.GetStr(conf.Token)))
}

// InstanceArchive rebuilds the archive signer from the current token setting.
func InstanceArchive() {
	mu.Lock()
	defer mu.Unlock()
	instanceArchive = sign.NewHMACSign([]byte(setting.GetStr(conf.Token) + "-archive"))
}

// Reset rebuilds both signers atomically after the token setting changed, so
// that previously issued download/archive signatures stop verifying.
func Reset() {
	mu.Lock()
	defer mu.Unlock()
	token := setting.GetStr(conf.Token)
	instance = sign.NewHMACSign([]byte(token))
	instanceArchive = sign.NewHMACSign([]byte(token + "-archive"))
}
