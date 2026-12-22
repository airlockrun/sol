package executor

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// Pin the inode without opening devices or waiting on FIFOs. Reopen only
// the verified regular descriptor, never the caller-controlled path.
func openWorkspaceFile(path string) (*os.File, func() bool, error) {
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return nil, nil, err
	}
	defer unix.Close(fd)
	var before unix.Stat_t
	if unix.Fstat(fd, &before) != nil || before.Mode&unix.S_IFMT != unix.S_IFREG || before.Nlink != 1 {
		return nil, nil, os.ErrInvalid
	}
	f, err := os.Open("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return nil, nil, err
	}
	return f, func() bool {
		var after unix.Stat_t
		return unix.Fstat(int(f.Fd()), &after) == nil && after.Dev == before.Dev && after.Ino == before.Ino && after.Size == before.Size && after.Ctim == before.Ctim && after.Mtim == before.Mtim
	}, nil
}
