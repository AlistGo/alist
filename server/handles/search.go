package handles

import (
	"context"
	"math"
	"path"
	"strings"

	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/search"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
)

type SearchReq struct {
	model.SearchReq
	Password string `json:"password"`
}

type SearchResp struct {
	model.SearchNode
	Type int `json:"type"`
}

// searchScanBatchSize is the fixed page size used when scanning the search
// index for permission filtering, independent of the client-requested
// per_page so a small per_page cannot force many tiny backend queries.
const searchScanBatchSize = 500

// searchPageWindow returns the [start, end) range of authorized results that
// belong to the requested page. The arithmetic saturates instead of
// overflowing for very large page/per_page values, so such requests simply
// match no results instead of panicking on slice bounds.
func searchPageWindow(page, perPage int) (start, end int64) {
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 1
	}
	pagesBefore := int64(page - 1)
	size := int64(perPage)
	if pagesBefore > math.MaxInt64/size {
		return math.MaxInt64, math.MaxInt64
	}
	start = pagesBefore * size
	if start > math.MaxInt64-size {
		return start, math.MaxInt64
	}
	return start, start + size
}

// collectSearchPage scans search results in fixed-size batches, applies the
// allow filter to every hit, and returns only the requested page of
// authorized results together with the full authorized total. Only the
// requested page is buffered, so memory stays bounded by per_page no matter
// how many results match. Scanning stops as soon as ctx is canceled.
func collectSearchPage(ctx context.Context, page, perPage int,
	fetch func(page, perPage int) ([]model.SearchNode, error),
	allow func(model.SearchNode) bool) ([]model.SearchNode, int64, error) {
	start, end := searchPageWindow(page, perPage)
	var pageNodes []model.SearchNode
	var total int64
	for batchPage := 1; ; batchPage++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		nodes, err := fetch(batchPage, searchScanBatchSize)
		if err != nil {
			return nil, 0, err
		}
		if len(nodes) == 0 {
			break
		}
		for _, node := range nodes {
			if !allow(node) {
				continue
			}
			if total >= start && total < end {
				pageNodes = append(pageNodes, node)
			}
			total++
		}
		if len(nodes) < searchScanBatchSize {
			break
		}
	}
	return pageNodes, total, nil
}

func Search(c *gin.Context) {
	var (
		req SearchReq
		err error
	)
	if err = c.ShouldBind(&req); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	user := c.MustGet("user").(*model.User)
	req.Parent, err = user.JoinPath(req.Parent)
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	if err := req.Validate(); err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	page, perPage := req.Page, req.PerPage
	fetch := func(batchPage, batchSize int) ([]model.SearchNode, error) {
		req.Page = batchPage
		req.PerPage = batchSize
		nodes, _, err := search.Search(c, req.SearchReq)
		return nodes, err
	}
	allow := func(node model.SearchNode) bool {
		if !strings.HasPrefix(node.Parent, user.BasePath) {
			return false
		}
		meta, err := op.GetNearestMeta(node.Parent)
		if err != nil && !errors.Is(errors.Cause(err), errs.MetaNotFound) {
			return false
		}
		return common.CanAccessWithRoles(user, meta, path.Join(node.Parent, node.Name), req.Password)
	}
	pageNodes, total, err := collectSearchPage(c.Request.Context(), page, perPage, fetch, allow)
	if err != nil {
		if c.Request.Context().Err() != nil {
			// The client went away; there is nobody to respond to.
			return
		}
		common.ErrorResp(c, err, 500)
		return
	}
	common.SuccessResp(c, common.PageResp{
		Content: utils.MustSliceConvert(pageNodes, nodeToSearchResp),
		Total:   total,
	})
}

func nodeToSearchResp(node model.SearchNode) SearchResp {
	return SearchResp{
		SearchNode: node,
		Type:       utils.GetObjType(node.Name, node.IsDir),
	}
}
