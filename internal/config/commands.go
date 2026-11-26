package config

import (
	"strings"

	"github.com/mostlygeek/llama-swap/internal/dockerutil"
)

// SanitizeCommand cleans a possibly multi-line command and splits it into
// arguments. It delegates to dockerutil.SplitCommand so that command
// preprocessing has exactly one implementation — adoption matching and
// actual execution must never see different tokenizations of the same cmd.
func SanitizeCommand(cmdStr string) ([]string, error) {
	return dockerutil.SplitCommand(cmdStr)
}

func StripComments(cmdStr string) string {
	var cleanedLines []string
	for _, line := range strings.Split(cmdStr, "\n") {
		trimmed := strings.TrimSpace(line)
		// Skip comment lines
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		cleanedLines = append(cleanedLines, line)
	}
	return strings.Join(cleanedLines, "\n")
}
