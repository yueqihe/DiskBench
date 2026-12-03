//go:build !linux

package main

import "math"

func openRuntimeBenchmarkFile(path string, directIO bool) (WriteHandle, string, error) {
	f, err := openBenchmarkFile(path, directIO)
	return f, path, err
}

// Real hardware benchmarking runs only on Linux.
func filesystemFreeBytes(string) (int64, error) { return math.MaxInt64, nil }
