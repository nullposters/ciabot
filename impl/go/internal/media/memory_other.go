//go:build !linux

package media

import "errors"

// serviceMemory: only Linux has cgroups to read.
func serviceMemory() (memoryReader, error) { return nil, errors.New("not Linux") }
