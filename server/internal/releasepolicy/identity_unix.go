//go:build darwin || linux

package releasepolicy

import (
	"fmt"
	"os"
	"syscall"
)

func fileIdentity(path string) (string, error) {
	s, e := os.Lstat(path)
	if e != nil {
		return "", e
	}
	if !s.IsDir() || s.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("application path is not a real directory")
	}
	v := s.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", v.Dev, v.Ino), nil
}
