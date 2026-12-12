package bot

import (
	"errors"
	"io/fs"
	"testing"
)

func TestCgroupMemoryMax(t *testing.T) {
	files := map[string]string{
		"/sys/fs/cgroup/side.slice/side-ciabot.service/memory.max": "268435456\n",
		"/sys/fs/cgroup/side.slice/memory.max":                     "max\n",
		"/sys/fs/cgroup/tight.slice/memory.max":                    "1048576\n",
		"/sys/fs/cgroup/tight.slice/x.service/memory.max":          "268435456\n",
	}
	read := func(name string) ([]byte, error) {
		if s, ok := files[name]; ok {
			return []byte(s), nil
		}
		return nil, fs.ErrNotExist
	}
	tests := []struct {
		name, self string
		want       int64
	}{
		{"the service's own limit", "0::/side.slice/side-ciabot.service\n", 256 << 20},
		{"a parent's lower limit wins", "0::/tight.slice/x.service\n", 1 << 20},
		{"no limit anywhere", "0::/user.slice/user-1000.slice\n", 0},
		{"cgroup v1 only", "12:memory:/foo\n", 0},
		{"empty", "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cgroupMemoryMax(tt.self, read); got != tt.want {
				t.Errorf("cgroupMemoryMax(%q) = %d, want %d", tt.self, got, tt.want)
			}
		})
	}
	if got := cgroupMemoryMax("0::/a\n", func(string) ([]byte, error) { return nil, errors.New("denied") }); got != 0 {
		t.Errorf("unreadable files: %d, want 0", got)
	}
}
