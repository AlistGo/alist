package vivo_cloud

import (
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
)

// rootID is the folder ID vivo Cloud uses for "all files" when creating or
// moving; listing the root sends an empty folder ID instead.
const rootID = "-1"

type Addition struct {
	driver.RootID
	// Cookie holds the vivo account cookies of a sign-in, as a Cookie header.
	Cookie string `json:"cookie" type:"text" help:"Filled in by signing in on the storage page"`
}

var config = driver.Config{
	Name:              "VivoCloud",
	DefaultRoot:       rootID,
	LocalSort:         true,
	CheckStatus:       true,
	NoOverwriteUpload: true,
	Alert:             "info|Sign in on this page: scan the QR code with a vivo phone, or use the SMS code of the vivo account.",
}

func init() {
	op.RegisterDriver(func() driver.Driver { return &VivoCloud{} })
}
