package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMCPDataDir(t *testing.T) {
	host := t.TempDir()
	t.Chdir(host)
	// Even a project containing its own config must not be selected by default.
	require.NoError(t, os.Mkdir("data", 0700))
	require.NoError(t, os.WriteFile(filepath.Join("data", "config.json"), []byte("{}"), 0600))
	exe, err := os.Executable()
	require.NoError(t, err)
	expected := filepath.Join(filepath.Dir(exe), "data")
	dir, err := mcpDataDir("data", true)
	if err != nil {
		require.ErrorIs(t, err, os.ErrNotExist)
		require.ErrorContains(t, err, filepath.Join(expected, "config.json"))
	} else {
		require.Equal(t, expected, dir)
	}

	// Explicit --data retains normal relative and absolute path handling.
	for _, path := range []string{"data", filepath.Join(host, "data")} {
		dir, err := mcpDataDir(path, false)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(host, "data"), dir)
	}
	_, err = mcpDataDir("missing", false)
	require.ErrorContains(t, err, "--data")
	require.NoDirExists(t, "missing")
}
