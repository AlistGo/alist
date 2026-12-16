package webdav

import (
	"context"
	"encoding/xml"
	"strconv"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/server/common"
)

type quotaPathKey struct{}

var quotaUsedName = xml.Name{Space: "DAV:", Local: "quota-used-bytes"}
var quotaAvailableName = xml.Name{Space: "DAV:", Local: "quota-available-bytes"}

func quotaProperties(ctx context.Context, info model.Obj, names []xml.Name, lookup func(context.Context, string) (model.StorageQuota, error)) map[xml.Name]string {
	if !info.IsDir() {
		return nil
	}
	requested := false
	for _, name := range names {
		if name == quotaUsedName || name == quotaAvailableName {
			requested = true
			break
		}
	}
	resourcePath, ok := ctx.Value(quotaPathKey{}).(string)
	if !requested || !ok {
		return nil
	}
	// PROPFIND may also list an ancestor of an authorized folder. Being
	// allowed to traverse that ancestor does not grant access to its quota.
	user, _ := ctx.Value("user").(*model.User)
	if user == nil || (!user.IsAdmin() && !common.HasPermission(common.MergeRolePermissions(user, resourcePath), common.PermWebdavRead)) {
		return nil
	}
	q, err := lookup(ctx, resourcePath)
	if err != nil {
		return nil
	}
	return map[xml.Name]string{
		quotaUsedName:      strconv.FormatInt(q.Used, 10),
		quotaAvailableName: strconv.FormatInt(q.Available(), 10),
	}
}
