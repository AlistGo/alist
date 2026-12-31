//go:build windows || linux || darwin

package local

import (
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
)

func TestRelocateAtWithoutOverwrite(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "source.txt"), []byte("sample"), 0600))
	dir, err := os.Open(root)
	require.NoError(t, err)
	defer dir.Close()
	version, err := relocateAt(t.Context(), dir, "source.txt", dir, "新文件.txt", "")
	require.NoError(t, err)
	require.NotEmpty(t, version)
	_, err = relocateAt(t.Context(), dir, "source.txt", dir, "新文件.txt", version)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "source.txt"), []byte("original"), 0600))
	version, err = relocateAt(t.Context(), dir, "新文件.txt", dir, "source.txt", "")
	require.NoError(t, err)
	_, err = relocateAt(t.Context(), dir, "新文件.txt", dir, "source.txt", version)
	require.ErrorIs(t, err, os.ErrExist)
	content, err := os.ReadFile(filepath.Join(root, "source.txt"))
	require.NoError(t, err)
	require.Equal(t, "original", string(content))
}
