package cstcloud_capsule

import (
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
)

type Addition struct {
	Username string `json:"username" required:"true" help:"WebDAV username created in the data space's client access page. Note: the service currently only allows uploading .zip/.prop files over WebDAV"`
	Password string `json:"password" required:"true" help:"WebDAV password shown when the credential is created"`
	// The server rejects requests whose User-Agent does not contain the app
	// type the credential was created for ("Client type mismatch"). Zotero is
	// currently the only WebDAV app type offered, so it is the default here.
	UserAgent string `json:"user_agent" required:"true" default:"Mozilla/5.0 (compatible; Zotero/8.0) AList" help:"Must contain the app type chosen when creating the credential"`
	driver.RootPath
}

var config = driver.Config{
	Name:        "CSTCloudCapsule",
	LocalSort:   true,
	OnlyProxy:   true,
	DefaultRoot: "/",
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &CSTCloudCapsule{}
	})
}
