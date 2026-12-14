//go:build linux

package app

import (
	"errors"
	"syscall"
)

func checkCredentialFilesystem(path string) error {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return err
	}
	switch uint64(stat.Type) {
	case 0x2011bab0, 0x4d44, 0x5346544e, 0xff534d42:
		return errors.New("credentials require private OS storage, not FAT/exFAT/NTFS/SMB media")
	}
	return nil
}
