//go:build !linux

package system

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func diskUsage(path string) (total, used, free uint64, err error) {
	var st unix.Statfs_t
	if err = unix.Statfs(path, &st); err != nil {
		return 0, 0, 0, err
	}
	bsize := uint64(st.Bsize)
	total = st.Blocks * bsize
	free = st.Bavail * bsize
	used = (st.Blocks - st.Bfree) * bsize
	return total, used, free, nil
}

func loadAvg() [3]float64 {
	return [3]float64{}
}

func kernelRelease() string {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return ""
	}
	return unix.ByteSliceToString(u.Release[:])
}

func statDevMajorMinor(path string) (uint32, uint32, bool) {
	fi, err := osStat(path)
	if err != nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	dev := uint64(st.Dev)
	return unix.Major(dev), unix.Minor(dev), true
}
