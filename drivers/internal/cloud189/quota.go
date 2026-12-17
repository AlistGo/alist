// Package cloud189 shares the account capacity response across Tianyi clients.
package cloud189

import (
	"encoding/json"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

type capacity struct {
	Total json.Number `json:"totalSize" xml:"totalSize"`
	Used  json.Number `json:"usedSize" xml:"usedSize"`
}

type CapacityResponse struct {
	Code     int      `json:"res_code" xml:"res_code"`
	Personal capacity `json:"cloudCapacityInfo" xml:"cloudCapacityInfo"`
	Family   capacity `json:"familyCapacityInfo" xml:"familyCapacityInfo"`
}

func (r CapacityResponse) Quota(family bool) (model.StorageQuota, error) {
	if r.Code != 0 {
		return model.StorageQuota{}, quota.ErrMissing
	}
	space := r.Personal
	if family {
		space = r.Family
	}
	return quota.Parse(space.Total, space.Used)
}
