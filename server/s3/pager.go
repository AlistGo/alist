// Credits: https://pkg.go.dev/github.com/rclone/rclone@v1.65.2/cmd/serve/s3
// Package s3 implements a fake s3 server for alist
package s3

import (
	"sort"

	"github.com/alist-org/gofakes3"
)

// pager splits the object list into smulitply pages.
func (db *s3Backend) pager(list *gofakes3.ObjectList, page gofakes3.ListBucketPage) (*gofakes3.ObjectList, error) {
	// Prefixes and keys share one marker, so page through both in key order.
	sort.Slice(list.CommonPrefixes, func(i, j int) bool {
		return list.CommonPrefixes[i].Prefix < list.CommonPrefixes[j].Prefix
	})
	sort.Slice(list.Contents, func(i, j int) bool {
		return list.Contents[i].Key < list.Contents[j].Key
	})
	tokens := page.MaxKeys
	if tokens == 0 {
		tokens = 1000
	}
	prefixes, contents := list.CommonPrefixes, list.Contents
	if page.HasMarker {
		prefixes = prefixes[sort.Search(len(prefixes), func(i int) bool { return prefixes[i].Prefix > page.Marker }):]
		contents = contents[sort.Search(len(contents), func(i int) bool { return contents[i].Key > page.Marker }):]
	}

	response := gofakes3.NewObjectList()
	for ; tokens > 0 && len(prefixes)+len(contents) > 0; tokens-- {
		if len(contents) == 0 || (len(prefixes) > 0 && prefixes[0].Prefix < contents[0].Key) {
			response.AddPrefix(prefixes[0].Prefix)
			response.NextMarker = prefixes[0].Prefix
			prefixes = prefixes[1:]
		} else {
			response.Add(contents[0])
			response.NextMarker = contents[0].Key
			contents = contents[1:]
		}
	}

	response.IsTruncated = len(prefixes)+len(contents) > 0
	if !response.IsTruncated {
		response.NextMarker = ""
	}

	return response, nil
}
