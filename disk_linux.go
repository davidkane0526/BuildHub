package main

import (
	"errors"

	"golang.org/x/sys/unix"
)

func reserveDisk(directory string, size int64) error {
	var space unix.Statfs_t
	if err := unix.Statfs(directory, &space); err != nil {
		return err
	}
	if size < 0 || uint64(size)+(5<<30) > space.Bavail*uint64(space.Bsize) {
		return errors.New("Azure disk safety reserve would be exceeded")
	}
	return nil
}
