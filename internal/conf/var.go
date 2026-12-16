package conf

import (
	"net/url"
	"regexp"
	"sync"
)

var (
	BuiltAt    string
	GitAuthor  string
	GitCommit  string
	Version    string = "dev"
	WebVersion string
)

var (
	Conf *Config
	URL  *url.URL
)

var SlicesMap = make(map[string][]string)
var FilenameCharMap = make(map[string]string)
var PrivacyReg []*regexp.Regexp

// A closed channel signals that all enabled storages have finished loading.
// Readers can wait for the current load without polling or racing a reload.
var storageLoad = struct {
	sync.RWMutex
	ready chan struct{}
}{ready: make(chan struct{})}

func StoragesReady() <-chan struct{} {
	storageLoad.RLock()
	defer storageLoad.RUnlock()
	return storageLoad.ready
}

func BeginStorageLoad() {
	storageLoad.Lock()
	defer storageLoad.Unlock()
	select {
	case <-storageLoad.ready:
		storageLoad.ready = make(chan struct{})
	default:
	}
}

func FinishStorageLoad() {
	storageLoad.Lock()
	defer storageLoad.Unlock()
	select {
	case <-storageLoad.ready:
	default:
		close(storageLoad.ready)
	}
}

var (
	RawIndexHtml string
	ManageHtml   string
	IndexHtml    string
)
