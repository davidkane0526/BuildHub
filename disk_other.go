//go:build !linux

package main

import "errors"

func reserveDisk(string, int64) error {
	return errors.New("controller disk reservation requires Linux")
}
