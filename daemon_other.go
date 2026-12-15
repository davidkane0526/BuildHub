//go:build !linux

package main

import "errors"

func daemon([]string) error {
	return errors.New("buildhubd requires Linux")
}
