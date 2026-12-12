package guangyapan_open

import (
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
)

type Addition struct {
	ClientID     string `json:"client_id" required:"true" help:"Your approved GuangYaPan Open API client ID"`
	AccessToken  string `json:"access_token" type:"text" help:"Open API access token. Can be omitted when a refresh token is provided."`
	RefreshToken string `json:"refresh_token" type:"text" help:"Open API refresh token for unattended access"`
	DeviceID     string `json:"device_id" help:"Optional stable device ID if required for token refresh"`
	ExpiresAt    int64  `json:"expires_at" ignore:"true"`
	RootPath     string `json:"root_path" help:"Full folder path, e.g. /Movies. Empty mounts the account root."`
	PageSize     int    `json:"page_size" type:"number" default:"100"`
	OrderBy      int    `json:"order_by" type:"number" options:"0,1,2,3,4" default:"3"`
	SortType     int    `json:"sort_type" type:"number" options:"0,1" default:"1"`
	EnableWrite  bool   `json:"enable_write" type:"bool" help:"Enable approved create directory, rename and move operations"`
	EnableUpload bool   `json:"enable_upload" type:"bool" show_when:"enable_write=true" help:"Experimental. Only enable with upload permission and Aliyun OSS support. Existing names are rejected."`
}

func (d *GuangYaPanOpen) Config() driver.Config {
	return driver.Config{
		Name:        "GuangYaPan Open",
		CheckStatus: true,
		NoUpload:    !d.EnableWrite || !d.EnableUpload,
		Alert:       "info|Requires an approved Open API application and an active membership. Use OAuth tokens, not SMS login credentials. https://github.com/okatu-loli/go-guangyapan-open",
	}
}

func init() { op.RegisterDriver(func() driver.Driver { return &GuangYaPanOpen{} }) }
