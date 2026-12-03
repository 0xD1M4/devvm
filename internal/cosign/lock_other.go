//go:build !unix

package cosign

import "errors"

// Lock fails: the co-signer runs on Linux.
func Lock(string) (func(), error) { return nil, errors.New("devvm-cosign runs on Linux") }

// LockFile fails, as Lock does.
func LockFile(string, bool) (func(), error) { return nil, errors.New("devvm-cosign runs on Linux") }
