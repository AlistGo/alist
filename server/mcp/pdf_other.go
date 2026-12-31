//go:build !windows

package mcp

import "os/exec"

func configurePDFProcess(*exec.Cmd) {}
