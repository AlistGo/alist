package mcp

import (
	"bytes"
	"context"
	"strings"
	"testing"

	legacy "github.com/alist-org/alist/v3/drivers/115"
	open "github.com/alist-org/alist/v3/drivers/115_open"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/stretchr/testify/require"
)

// Keep real 115 object IDs, names and content checksums while replacing the
// network boundary. Repeated names are legal on this provider.
type fixture115 struct {
	*open.Open115
	folders []model.Obj
	data    []byte
}

func (f *fixture115) List(_ context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	if dir.GetID() == "0" {
		return f.folders, nil
	}
	if dir.GetID() != "1" {
		return nil, context.Canceled
	}
	return []model.Obj{&open.Obj{Fid: "2", Fc: "1", Fn: "fixture.md", FS: int64(len(f.data)), Sha1: strings.ToUpper(utils.HashData(utils.SHA1, f.data))}}, nil
}

func (f *fixture115) Link(_ context.Context, obj model.Obj, _ model.LinkArgs) (*model.Link, error) {
	if obj.GetID() != "2" {
		return nil, context.Canceled
	}
	return &model.Link{MFile: model.NewNopMFile(bytes.NewReader(f.data))}, nil
}

func Test115ReviewedSource(t *testing.T) {
	for _, d := range []driver.Driver{new(legacy.Pan115), new(open.Open115)} {
		_, canWrite := d.(driver.ExclusiveCreator)
		require.False(t, canWrite)
	}
	d := &fixture115{Open115: new(open.Open115), data: []byte("hello")}
	d.RootFolderID = "0"
	d.folders = []model.Obj{&open.Obj{Fid: "1", Fc: "0", Fn: "project"}}
	l := location{storage: d, dir: "/project"}
	dir, files, err := l.liveListing(t.Context())
	require.NoError(t, err)
	require.Equal(t, "1", dir.GetID())
	require.Len(t, files, 1)
	l.obj = model.UnwrapObj(files[0])
	data, err := readPlanSource(t.Context(), l)
	require.NoError(t, err)
	require.Equal(t, d.data, data)
	require.True(t, matchesSource(l.obj, data))
	require.False(t, matchesSource(l.obj, []byte("other")))
	d.folders = append(d.folders, &open.Obj{Fid: "3", Fc: "0", Fn: "project"})
	_, _, err = l.liveListing(t.Context())
	require.Error(t, err)
	d.folders = nil
	_, _, err = l.liveListing(t.Context())
	require.Error(t, err)
}
