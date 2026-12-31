package cmd

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/alist-org/alist/v3/cmd/flags"
	"github.com/alist-org/alist/v3/internal/bootstrap"
	mcpserver "github.com/alist-org/alist/v3/server/mcp"
	"github.com/spf13/cobra"
)

var MCPCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Start MCP server in STDIO mode",
	Long: `Start an MCP server over STDIO using an existing AList installation.
By default, read data/config.json next to the executable. Use --data to
select another existing data directory (prefer an absolute path).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		dir, err := mcpDataDir(flags.DataDir, !cmd.Flags().Changed("data") || flags.ForceBinDir)
		if err != nil {
			return err
		}
		// Existing configs contain relative paths such as data/data.db and data/temp.
		// Resolve them from the installation, never from the connector's project.
		if err := os.Chdir(filepath.Dir(dir)); err != nil {
			return err
		}
		flags.DataDir = dir
		flags.MCPStdio = true
		Init()
		bootstrap.LoadStorages()
		bootstrap.InitTaskManager()
		username, _ := cmd.Flags().GetString("user")
		return mcpserver.ServeStdio(username)
	},
}

func mcpDataDir(dir string, useBinDir bool) (string, error) {
	if useBinDir && !filepath.IsAbs(dir) {
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(filepath.Dir(exe), dir)
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	config := filepath.Join(dir, "config.json")
	info, err := os.Stat(config)
	if err != nil {
		return "", fmt.Errorf("MCP requires an existing AList configuration (use --data): %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("MCP requires a regular configuration file at %s", config)
	}
	return dir, nil
}

func init() {
	MCPCmd.Flags().String("user", "admin", "Username for MCP operations")
	RootCmd.AddCommand(MCPCmd)
}
