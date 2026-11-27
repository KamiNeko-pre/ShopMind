//go:build faultinject

package service

import "os"

func testFaultPoint(point string) {
	if os.Getenv("GOSHOP_TEST_FAULT_POINT") == point {
		os.Exit(137)
	}
}
