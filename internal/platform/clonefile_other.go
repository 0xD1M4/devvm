//go:build !darwin && !linux

package platform

import "errors"

// noFollow is none on this system.
const noFollow = 0

// cloneFile can't clone on this system: CloneFile copies.
func cloneFile(string, string) error { return errors.New("no clones on this system") }
