//go:build !linux

package media

import (
	"context"
	"os/exec"
)

// limitedCommand is the command for t. Its limits are set as it starts (Windows), or not at all.
func limitedCommand(ctx context.Context, _ tool, path string, args []string) *exec.Cmd {
	return exec.CommandContext(ctx, path, args...)
}
