package main

import "os"

func cleanupBenchmarkFile(handle WriteHandle, path string) error {
	if private, ok := handle.(interface{ cleanup() error }); ok {
		return private.cleanup()
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
