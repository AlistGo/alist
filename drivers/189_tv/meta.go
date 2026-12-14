package _189_tv

import (
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
)

type Addition struct {
	driver.RootID
	AccessToken    string `json:"access_token" help:"Leave blank to sign in using the QR code or login link"`
	LoginUUID      string `json:"login_uuid" ignore:"true"`
	OrderBy        string `json:"order_by" type:"select" options:"filename,filesize,lastOpTime" default:"filename"`
	OrderDirection string `json:"order_direction" type:"select" options:"asc,desc" default:"asc"`
	Type           string `json:"type" type:"select" options:"personal,family" default:"personal"`
	FamilyID       string `json:"family_id"`
	RapidUpload    bool   `json:"rapid_upload"`
}

var config = driver.Config{
	Name:        "189CloudTV",
	DefaultRoot: "-11",
	CheckStatus: true,
	Alert:       "info|Leave login fields blank, save, then open the login link or scan the QR code in the storage status. After signing in, disable and enable the storage.",
}

func init() {
	op.RegisterDriver(func() driver.Driver { return &Cloud189TV{} })
}
