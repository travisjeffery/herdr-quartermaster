//go:build !linux

package main

func initFastTestTmpDir() func() {
	return func() {}
}
