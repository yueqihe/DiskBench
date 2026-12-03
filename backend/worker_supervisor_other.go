//go:build !linux

package main

import "errors"

func hardenWebProcess() error { return nil }
func runRootSupervisor() error {
	return errors.New("privilege-separated production mode requires Linux")
}
