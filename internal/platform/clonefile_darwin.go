package platform

import "golang.org/x/sys/unix"

// noFollow refuses a link in a file's place.
const noFollow = unix.O_NOFOLLOW

// cloneFile clones src to dst with clonefile, APFS's copy that shares
// src's blocks, a link at src not followed.
func cloneFile(src, dst string) error { return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) }
