package wps

import (
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/op"
)

type Addition struct {
	driver.RootPath
	Cookie   string `json:"cookie" type:"text" help:"Scan the QR code or enter the kdocs.cn Cookie containing wps_sid."`
	Mode     string `json:"mode" type:"select" options:"Auto,Personal,Business" default:"Auto" help:"Fallback if WPS does not report the account type. Auto defaults to Personal."`
	CustomUA string `json:"custom_ua" help:"Optional User-Agent for WPS requests."`
}

var config = driver.Config{
	Name:        "WPS",
	LocalSort:   true,
	DefaultRoot: "/",
	CheckStatus: true,
	OnlyProxy:   true, // Signed downloads require the WPS User-Agent and Referer.
}

func init() {
	op.RegisterDriver(func() driver.Driver { return &Wps{} })
}
