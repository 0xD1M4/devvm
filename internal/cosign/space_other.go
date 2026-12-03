//go:build !linux

package cosign

import "errors"

// freeSpace fails: the co-signer runs on Linux, and the tests elsewhere
// give a VM's free space themselves (VMConfig.freeSpace).
func freeSpace(string) (uint64, error) { return 0, errors.New("devvm-cosign runs on Linux") }
