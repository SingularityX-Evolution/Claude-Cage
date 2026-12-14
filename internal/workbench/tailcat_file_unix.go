//go:build !windows

package workbench

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Pin the parent before opening a credential or lock. Reject special files,
// aliases and writable parents before performing any mutation.
func openTailcatFile(path string, create bool) (*os.File, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("absolute Tailcat path required")
	}
	dir, err := unix.Open(filepath.Dir(path), unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)
	var st unix.Stat_t
	if unix.Fstat(dir, &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&0022 != 0 {
		return nil, errors.New("unsafe Tailcat directory")
	}
	flags := unix.O_RDONLY
	if create {
		flags = unix.O_RDWR | unix.O_CREAT
	}
	fd, err := unix.Openat(dir, filepath.Base(path), flags|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if unix.Fstat(fd, &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&07777 != 0600 {
		unix.Close(fd)
		return nil, errors.New("unsafe Tailcat file")
	}
	return os.NewFile(uintptr(fd), path), nil
}
