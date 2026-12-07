//go:build !linux

package hostfacts

import "errors"

// Edges run on Linux; elsewhere the kernel facts are not reported.
func kernelVersion() string { return "" }

func landlockABI() int32 { return 0 }

func shmSize(string) (uint64, error) { return 0, errors.ErrUnsupported }
