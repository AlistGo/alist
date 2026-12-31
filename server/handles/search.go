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

const (
	// searchScanBatchSize is the fixed page size used when scanning the
	// search index for permission filtering, independent of the
	// client-requested per_page so a small per_page cannot force many
	// tiny backend queries.
	searchScanBatchSize = 500
	// maxSearchScanItems bounds how many raw hits one request scans, so a
	// broad query on a large index cannot run unbounded backend queries.
	maxSearchScanItems = 10000
	// maxSearchPerPage caps the client-requested per_page, matching
	// server/mcp/tools_read.go, so one response cannot buffer and
	// serialize an arbitrarily large page.
	maxSearchPerPage = 500
)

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
// authorized results together with the authorized total among the scanned
// hits. Only the requested page is buffered, and per_page is clamped to
// maxSearchPerPage, so memory stays bounded no matter how many results
// match. Scanning stops at maxSearchScanItems raw hits, when the backend
// total is exhausted, or as soon as ctx is canceled. fetch returns the
// batch, the backend's total hit count, and an error.
func collectSearchPage(ctx context.Context, page, perPage int,
	fetch func(page, perPage int) ([]model.SearchNode, int64, error),
	allow func(model.SearchNode) bool) ([]model.SearchNode, int64, error) {
	if perPage > maxSearchPerPage {
		perPage = maxSearchPerPage
	}
	start, end := searchPageWindow(page, perPage)
	var pageNodes []model.SearchNode
	var total int64
	var scanned int64
	for batchPage := 1; scanned < maxSearchScanItems; batchPage++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		nodes, backendTotal, err := fetch(batchPage, searchScanBatchSize)
		if err != nil {
			return nil, 0, err
		}
		if len(nodes) == 0 {
			break
		}
		for _, node := range nodes {
			scanned++
			if allow(node) {
				if total >= start && total < end {
					pageNodes = append(pageNodes, node)
				}
				total++
			}
			if scanned >= maxSearchScanItems {
				break
			}
		}
		if len(nodes) < searchScanBatchSize || (backendTotal > 0 && scanned >= backendTotal) {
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
	if perPage > maxSearchPerPage {
		perPage = maxSearchPerPage
	}
	fetch := func(batchPage, batchSize int) ([]model.SearchNode, int64, error) {
		req.Page = batchPage
		req.PerPage = batchSize
		return search.Search(c, req.SearchReq)
	}
	// Cache GetNearestMeta per parent directory for this request, since
	// many hits usually share the same parent.
	type metaEntry struct {
		meta *model.Meta
		ok   bool
	}
	metaCache := make(map[string]metaEntry)
	allow := func(node model.SearchNode) bool {
		if !strings.HasPrefix(node.Parent, user.BasePath) {
			return false
		}
		entry, cached := metaCache[node.Parent]
		if !cached {
			meta, err := op.GetNearestMeta(node.Parent)
			entry = metaEntry{
				meta: meta,
				ok:   err == nil || errors.Is(errors.Cause(err), errs.MetaNotFound),
			}
			metaCache[node.Parent] = entry
		}
		if !entry.ok {
			return false
		}
		return common.CanAccessWithRoles(user, entry.meta, path.Join(node.Parent, node.Name), req.Password)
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
