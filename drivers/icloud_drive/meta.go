package icloud_drive

import (
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
)

const (
	regionGlobal = "global"
	regionChina  = "china"

	defaultClientID = "d39ba9916b7251055b22c7f910e2ea796ee65e98b2ddecea8f5dde8d9d1a815d"
)

type Addition struct {
	driver.RootID
	AppleID  string `json:"apple_id" required:"true" help:"Apple ID (email or phone)"`
	Password string `json:"password" required:"true" type:"text" help:"Regular Apple ID password. App-specific passwords are NOT accepted"`
	Region   string `json:"region" type:"select" options:"global,china" default:"global" help:"china = accounts hosted on iCloud.com.cn (detected automatically in most cases)"`

	// Filled in by the sign-in on the storage page.
	TrustToken string `json:"trust_token" type:"text" help:"Filled in by signing in. Valid for about 30 days"`
	Cookies    string `json:"cookies" type:"text" help:"Filled in by signing in"`

	ClientID   string `json:"client_id" default:"d39ba9916b7251055b22c7f910e2ea796ee65e98b2ddecea8f5dde8d9d1a815d" help:"iCloud web client ID, keep the default"`
	PCSTimeout int    `json:"pcs_wait_seconds" type:"number" default:"60" help:"Advanced Data Protection only: how long to wait for approval on a trusted device"`
}

var config = driver.Config{
	Name:              "iCloudDrive",
	LocalSort:         true,
	DefaultRoot:       rootDriveID,
	NoOverwriteUpload: true,
	Alert: "info|Sign in with your Apple ID on this page and enter the code shown on your Apple device. " +
		"The sign-in lasts about 30 days, then sign in again. Deleted files go to \"Recently Deleted\".",
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &ICloudDrive{}
	})
}
