package s3

import (
	"reflect"
	"testing"
	"time"

	"github.com/alist-org/gofakes3"
)

func TestPagerWalksEveryKeyOnce(t *testing.T) {
	// Modification times run against key order.
	newList := func() *gofakes3.ObjectList {
		list := gofakes3.NewObjectList()
		list.AddPrefix("d")
		list.AddPrefix("b")
		now := time.Now()
		for i, key := range []string{"a", "c", "e"} {
			list.Add(&gofakes3.Content{
				Key:          key,
				LastModified: gofakes3.NewContentTime(now.Add(-time.Duration(i) * time.Hour)),
			})
		}
		return list
	}

	for maxKeys := int64(1); maxKeys <= 6; maxKeys++ {
		page := gofakes3.ListBucketPage{MaxKeys: maxKeys}
		var got []string
		for requests := 0; ; requests++ {
			if requests == 10 {
				t.Fatalf("max-keys=%d: listing never ends, got %v", maxKeys, got)
			}
			res, err := (&s3Backend{}).pager(newList(), page)
			if err != nil {
				t.Fatal(err)
			}
			if n := int64(len(res.CommonPrefixes) + len(res.Contents)); n > maxKeys {
				t.Fatalf("max-keys=%d: page has %d entries", maxKeys, n)
			}
			for _, p := range res.CommonPrefixes {
				got = append(got, p.Prefix)
			}
			for _, c := range res.Contents {
				got = append(got, c.Key)
			}
			if !res.IsTruncated {
				break
			}
			page.HasMarker, page.Marker = true, res.NextMarker
		}
		seen := map[string]int{}
		for _, key := range got {
			seen[key]++
		}
		if want := map[string]int{"a": 1, "b": 1, "c": 1, "d": 1, "e": 1}; !reflect.DeepEqual(seen, want) {
			t.Errorf("max-keys=%d: got %v, want every key once", maxKeys, got)
		}
	}
}
