package db

import (
	stdpath "path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestDeleteSearchNodesByParent(t *testing.T) {
	conf.Conf = conf.DefaultConfig()
	d, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	Init(d)
	t.Cleanup(Close)

	nodes := []model.SearchNode{
		{Parent: "/", Name: "local", IsDir: true},
		{Parent: "/local", Name: "docs", IsDir: true},
		{Parent: "/local", Name: "docs2", IsDir: true},
		{Parent: "/local", Name: "a.txt"},
		{Parent: "/local/docs", Name: "a.txt"},
		{Parent: "/local/docs/sub", Name: "b.txt"},
	}
	cases := []struct {
		name string
		path string
		want []string // full paths left in the index
	}{
		{"file", "/local/a.txt", []string{"/local", "/local/docs", "/local/docs2", "/local/docs/a.txt", "/local/docs/sub/b.txt"}},
		{"folder", "/local/docs", []string{"/local", "/local/docs2", "/local/a.txt"}},
		{"folder with trailing slash", "/local/docs/", []string{"/local", "/local/docs2", "/local/a.txt"}},
		{"top level folder", "/local", nil},
		{"root", "/", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := ClearSearchNodes(); err != nil {
				t.Fatal(err)
			}
			batch := append([]model.SearchNode(nil), nodes...)
			if err := BatchCreateSearchNodes(&batch); err != nil {
				t.Fatal(err)
			}
			if err := DeleteSearchNodesByParent(c.path); err != nil {
				t.Fatal(err)
			}
			var left []model.SearchNode
			if err := db.Find(&left).Error; err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, n := range left {
				got = append(got, stdpath.Join(n.Parent, n.Name))
			}
			slices.Sort(got)
			slices.Sort(c.want)
			if !slices.Equal(got, c.want) {
				t.Fatalf("left in index: %v, want %v", got, c.want)
			}
		})
	}
}
