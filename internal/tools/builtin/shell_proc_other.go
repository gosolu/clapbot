//go:build !unix

package builtin

import (
	"os/exec"
	"time"
)

func prepareShellCmd(cmd *exec.Cmd) {
	cmd.WaitDelay = 2 * time.Second
}
