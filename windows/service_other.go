//go:build !windows

package main

import "errors"

func serviceCommand([]string) error {
	return errors.New("Dienste gibt es nur unter Windows")
}
