//go:build !windows

package camoufoxnative

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
)

// configureBrowserProcess 将 Camoufox 隔离到独立进程组，便于关闭时一次性回收全部子进程
func configureBrowserProcess(command *exec.Cmd, _ bool) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

type browserTree struct{}

func attachBrowserProcess(*exec.Cmd) (browserTree, error) {
	return browserTree{}, nil
}

func releaseBrowserTree(browserTree) {}

func waitBrowserTreeExited(context.Context, *browserProcess) error {
	return nil
}

func terminateBrowserProcess(_ context.Context, process *browserProcess) error {
	if process == nil || process.command == nil || process.command.Process == nil {
		return nil
	}
	err := syscall.Kill(-process.command.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
