//go:build !linux

package main

func initFastTestTmpDir() func() {
	return func() {}
}

func isExecTmpfsWithSpace(string, uint64) bool { return false }
