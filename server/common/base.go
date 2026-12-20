package common

import (
	"fmt"
	"net/http"
	stdpath "path"
	"strings"

	"github.com/alist-org/alist/v3/internal/conf"
)

func GetApiUrl(r *http.Request) string {
	api := conf.Conf.SiteURL
	if strings.HasPrefix(api, "http") {
		return strings.TrimSuffix(api, "/")
	}
	if r != nil {
		protocol := "http"
		if r.TLS != nil {
			protocol = "https"
		}
		// X-Forwarded-Host / X-Forwarded-Proto are client-controlled unless a
		// trusted proxy is configured, and they feed redirect_uri and share
		// URLs. Set SiteURL when deployed behind a TLS-terminating proxy.
		api = fmt.Sprintf("%s://%s", protocol, stdpath.Join(r.Host, api))
	}
	api = strings.TrimSuffix(api, "/")
	return api
}
