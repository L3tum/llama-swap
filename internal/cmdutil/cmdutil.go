// Package cmdutil provides command-line string utilities shared by the
// packages that preprocess model commands, without depending on any of
// them.
package cmdutil

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/billziss-gh/golib/shlex"
)

// SplitCommand cleans a possibly multi-line command (comment lines and
// trailing-backslash continuations) and splits it into arguments using
// shell quoting rules.
func SplitCommand(cmdStr string) ([]string, error) {
	var cleanedLines []string
	for _, line := range strings.Split(cmdStr, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasSuffix(trimmed, "\\") {
			cleanedLines = append(cleanedLines, strings.TrimSuffix(trimmed, "\\")+" ")
		} else {
			cleanedLines = append(cleanedLines, line)
		}
	}
	cmdStr = strings.Join(cleanedLines, "\n")

	var args []string
	if runtime.GOOS == "windows" {
		args = shlex.Windows.Split(cmdStr)
	} else {
		args = shlex.Posix.Split(cmdStr)
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("empty command")
	}
	return args, nil
}
