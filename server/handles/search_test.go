package handles

import (
	"context"
	"fmt"
	"math"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
)

// fakeSearchIndex serves nodes in pages like search.Search does and records
// the page sizes it was asked for.
type fakeSearchIndex struct {
	nodes     []model.SearchNode
	pageSizes []int
}

func (f *fakeSearchIndex) fetch(page, perPage int) ([]model.SearchNode, int64, error) {
	f.pageSizes = append(f.pageSizes, perPage)
	start := (page - 1) * perPage
	if start >= len(f.nodes) {
		return nil, int64(len(f.nodes)), nil
	}
	end := start + perPage
	if end > len(f.nodes) {
		end = len(f.nodes)
	}
	return f.nodes[start:end], int64(len(f.nodes)), nil
}

func searchNodes(count int, denied map[int]bool) []model.SearchNode {
	nodes := make([]model.SearchNode, count)
	for i := range nodes {
		name := fmt.Sprintf("file-%d", i)
		if denied[i] {
			name = "denied-" + name
		}
		nodes[i] = model.SearchNode{Parent: "/data", Name: name}
	}
	return nodes
}

func allowNotDenied(node model.SearchNode) bool {
	return len(node.Name) < 7 || node.Name[:7] != "denied-"
}

func nodeNames(nodes []model.SearchNode) []string {
	names := make([]string, len(nodes))
	for i, node := range nodes {
		names[i] = node.Name
	}
	return names
}

func TestCollectSearchPageFiltersAcrossPagesAndCountsTotal(t *testing.T) {
	// More than one scan batch, with denied hits scattered across batches,
	// so filtering and the total must span every batch.
	denied := map[int]bool{0: true, 499: true, 500: true, 1200: true}
	index := &fakeSearchIndex{nodes: searchNodes(1500, denied)}

	pageNodes, total, err := collectSearchPage(context.Background(), 2, 10, index.fetch, allowNotDenied)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1496 {
		t.Fatalf("total = %d, want 1496", total)
	}
	// Authorized results 10..19 are raw indexes 11..20 (index 0 is denied).
	want := make([]string, 10)
	for i := range want {
		want[i] = fmt.Sprintf("file-%d", i+11)
	}
	got := nodeNames(pageNodes)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("page = %v, want %v", got, want)
	}
	for _, size := range index.pageSizes {
		if size != searchScanBatchSize {
			t.Fatalf("fetch page size = %d, want fixed batch %d", size, searchScanBatchSize)
		}
	}
}

func TestCollectSearchPageOutOfRangePageStillCountsTotal(t *testing.T) {
	index := &fakeSearchIndex{nodes: searchNodes(25, map[int]bool{3: true})}

	pageNodes, total, err := collectSearchPage(context.Background(), 100, 10, index.fetch, allowNotDenied)
	if err != nil {
		t.Fatal(err)
	}
	if total != 24 {
		t.Fatalf("total = %d, want 24", total)
	}
	if len(pageNodes) != 0 {
		t.Fatalf("page = %v, want empty", nodeNames(pageNodes))
	}
}

func TestCollectSearchPageHugePageAndPerPageDoNotOverflow(t *testing.T) {
	index := &fakeSearchIndex{nodes: searchNodes(5, nil)}

	pageNodes, total, err := collectSearchPage(context.Background(), math.MaxInt, math.MaxInt, index.fetch, allowNotDenied)
	if err != nil {
		t.Fatal(err)
	}
	if total != 5 {
		t.Fatalf("total = %d, want 5", total)
	}
	if len(pageNodes) != 0 {
		t.Fatalf("page = %v, want empty", nodeNames(pageNodes))
	}

	// A huge per_page on page 1 returns everything without overflow.
	index = &fakeSearchIndex{nodes: searchNodes(5, nil)}
	pageNodes, total, err = collectSearchPage(context.Background(), 1, math.MaxInt, index.fetch, allowNotDenied)
	if err != nil {
		t.Fatal(err)
	}
	if total != 5 || len(pageNodes) != 5 {
		t.Fatalf("total = %d, page len = %d, want 5 and 5", total, len(pageNodes))
	}
}

func TestCollectSearchPageStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	index := &fakeSearchIndex{nodes: searchNodes(1500, nil)}

	if _, _, err := collectSearchPage(ctx, 1, 10, index.fetch, allowNotDenied); err == nil {
		t.Fatal("expected context error, got nil")
	}
	if len(index.pageSizes) != 0 {
		t.Fatalf("fetched %d batches after cancel, want 0", len(index.pageSizes))
	}
}

func TestSearchPageWindowSaturates(t *testing.T) {
	if start, end := searchPageWindow(3, 10); start != 20 || end != 30 {
		t.Fatalf("window(3, 10) = (%d, %d), want (20, 30)", start, end)
	}
	if start, end := searchPageWindow(math.MaxInt, math.MaxInt); start != math.MaxInt64 || end != math.MaxInt64 {
		t.Fatalf("window(MaxInt, MaxInt) = (%d, %d), want saturated", start, end)
	}
	if start, end := searchPageWindow(2, math.MaxInt); start != math.MaxInt64 || end != math.MaxInt64 {
		t.Fatalf("window(2, MaxInt) = (%d, %d), want saturated end", start, end)
	}
}

func TestCollectSearchPageClampsHugePerPage(t *testing.T) {
	index := &fakeSearchIndex{nodes: searchNodes(1200, nil)}

	pageNodes, total, err := collectSearchPage(context.Background(), 1, 1000000, index.fetch, allowNotDenied)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1200 {
		t.Fatalf("total = %d, want 1200", total)
	}
	if len(pageNodes) != maxSearchPerPage {
		t.Fatalf("page len = %d, want clamped %d", len(pageNodes), maxSearchPerPage)
	}
}

func TestCollectSearchPageStopsAtMaxScanItems(t *testing.T) {
	index := &fakeSearchIndex{nodes: searchNodes(maxSearchScanItems+2500, nil)}

	pageNodes, total, err := collectSearchPage(context.Background(), 1, 10, index.fetch, allowNotDenied)
	if err != nil {
		t.Fatal(err)
	}
	if total != maxSearchScanItems {
		t.Fatalf("total = %d, want scan cap %d", total, maxSearchScanItems)
	}
	if len(pageNodes) != 10 {
		t.Fatalf("page len = %d, want 10", len(pageNodes))
	}
	if want := maxSearchScanItems / searchScanBatchSize; len(index.pageSizes) != want {
		t.Fatalf("fetched %d batches, want %d", len(index.pageSizes), want)
	}
}

func TestCollectSearchPageStopsWhenBackendTotalExhausted(t *testing.T) {
	// Exactly one full batch: backendTotal lets the scan stop without an
	// extra empty-page fetch.
	index := &fakeSearchIndex{nodes: searchNodes(searchScanBatchSize, nil)}

	pageNodes, total, err := collectSearchPage(context.Background(), 1, 10, index.fetch, allowNotDenied)
	if err != nil {
		t.Fatal(err)
	}
	if total != searchScanBatchSize {
		t.Fatalf("total = %d, want %d", total, searchScanBatchSize)
	}
	if len(pageNodes) != 10 {
		t.Fatalf("page len = %d, want 10", len(pageNodes))
	}
	if len(index.pageSizes) != 1 {
		t.Fatalf("fetched %d batches, want 1", len(index.pageSizes))
	}
}
