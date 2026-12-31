package guangyapan

import (
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
)

type Addition struct {
	RootPath     string `json:"root_path" help:"Full path of the root folder in GuangYa Pan"`
	PhoneNumber  string `json:"phone_number" type:"text" help:"Phone number to sign in with by SMS, e.g. +86 13800000000"`
	AccessToken  string `json:"access_token" type:"text" help:"Filled in by the SMS sign-in on this page; optional when refresh_token is set"`
	RefreshToken string `json:"refresh_token" type:"text" help:"Filled in by the SMS sign-in on this page; used to renew the access token"`
	ClientID     string `json:"client_id" default:"aMe-8VSlkrbQXpUR"`
	DeviceID     string `json:"device_id" help:"Optional custom device ID (32 hex characters); generated when empty and saved by the sign-in"`
	PageSize     int    `json:"page_size" type:"number" default:"100"`
	OrderBy      int    `json:"order_by" type:"number" options:"0,1,2,3,4" default:"3" help:"Sort field used by the file list"`
	SortType     int    `json:"sort_type" type:"number" options:"0,1" default:"1" help:"Sort direction used by the file list"`
}

var config = driver.Config{
	Name:              "GuangYaPan",
	LocalSort:         false,
	OnlyLocal:         false,
	OnlyProxy:         false,
	NoCache:           false,
	NoUpload:          false,
	NeedMs:            false,
	DefaultRoot:       "",
	CheckStatus:       true,
	Alert:             "info|Sign in with SMS on this page: enter the phone number, then the code sent to it. The access and refresh tokens are saved with the storage and renewed automatically.",
	NoOverwriteUpload: true,
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &GuangYaPan{}
	})
}
