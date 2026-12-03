package cosign

import "syscall"

// freeSpace is the space free to the co-signer's user on dir's file
// system, in bytes.
func freeSpace(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil { //nolint:forbidigo // the co-signer imports nothing of devvm's but internal/minisign and internal/baseindex, so not platform.Host
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil //nolint:gosec // a file system's block size, never negative
}
