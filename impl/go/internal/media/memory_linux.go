package media

import "os"

// serviceMemory is the memoryReader for the bot's cgroup, or why there is none.
func serviceMemory() (memoryReader, error) {
	self, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil, err
	}
	return cgroupReader(string(self), os.ReadFile)
}
