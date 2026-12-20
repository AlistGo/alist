package oppo_cloud

import (
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
)

type Addition struct {
	driver.RootID
	Cookie   string `json:"cookie" type:"text" help:"Private OPPO Cloud web session, filled in when you sign in with the QR code or SMS on this page. Leave it blank and sign in on this page."`
	DeviceID string `json:"device_id" ignore:"true"`
}

var config = driver.Config{
	Name:        "OPPOCloud",
	DefaultRoot: "-1",
	LocalSort:   true,
	NoUpload:    true,
	OnlyProxy:   true, // downloads are POST requests: AList fetches them
	CheckStatus: true,
	Alert:       "warning|OPPO Cloud's web drive can only browse, download and delete (to the recycle bin). Uploading, creating folders, renaming and moving are not offered by the web version. Only accounts of mainland China are supported.",
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &OPPOCloud{}
	})
}
