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

	TwoFACode string `json:"two_fa_code" help:"Save once to get a code pushed to your trusted Apple devices, then enter the 6-digit code here and save again. Enter 'sms' (or 'sms:2' for the 2nd phone) to receive it by text message instead"`

	// Credentials below are filled in automatically after a successful login.
	TrustToken string `json:"trust_token" type:"text" help:"Filled in automatically after 2FA. Valid for about 30 days"`
	Cookies    string `json:"cookies" type:"text" help:"Filled in automatically"`
	AuthState  string `json:"auth_state" type:"text" help:"Pending 2FA session, filled in automatically. Do not edit"`

	ClientID   string `json:"client_id" default:"d39ba9916b7251055b22c7f910e2ea796ee65e98b2ddecea8f5dde8d9d1a815d" help:"iCloud web client ID, keep the default"`
	PCSTimeout int    `json:"pcs_wait_seconds" type:"number" default:"60" help:"Advanced Data Protection only: how long to wait for approval on a trusted device"`
}

var config = driver.Config{
	Name:              "iCloudDrive",
	LocalSort:         true,
	DefaultRoot:       rootDriveID,
	NoOverwriteUpload: true,
	Alert: "info|Login needs two-factor authentication: save once, then enter the code pushed to your Apple device in \"two_fa_code\" and save again. " +
		"The trust token lasts about 30 days, after which you have to repeat this. Deleted files go to \"Recently Deleted\".",
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &ICloudDrive{}
	})
}
