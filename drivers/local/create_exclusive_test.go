package local

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/stretchr/testify/require"
)

func TestCreateExclusiveDoesNotReplaceEmptyOrExistingFile(t *testing.T) {
	d := new(Local)
	d.RootFolderPath = t.TempDir()
	dir := &model.Object{Path: d.RootFolderPath, IsFolder: true}
	require.NoError(t, d.CreateExclusive(t.Context(), dir, "zero.txt", nil))
	require.Error(t, d.CreateExclusive(t.Context(), dir, "zero.txt", []byte("data")))
	require.Error(t, d.CreateExclusive(t.Context(), dir, "../other", nil))
	data, err := os.ReadFile(filepath.Join(d.RootFolderPath, "zero.txt"))
	require.NoError(t, err)
	require.Empty(t, data)
	files, err := os.ReadDir(d.RootFolderPath)
	require.NoError(t, err)
	require.Len(t, files, 1)
}
