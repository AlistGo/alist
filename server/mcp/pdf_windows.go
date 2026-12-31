package mcp

import (
	"os/exec"
	"syscall"
)

func configurePDFProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}
