package workbench

import (
	"errors"
	"github.com/Lee-xeo/Claude-Cage/internal/host"
	"os"
)

func openTailcatFile(path string, create bool) (*os.File, error) {
	if err := host.CheckPrivateFile(path); err != nil && !(create && os.IsNotExist(err)) {
		return nil, err
	}
	flags := os.O_RDONLY
	if create {
		flags = os.O_RDWR | os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	info, e := os.Lstat(path)
	if err != nil || e != nil || !st.Mode().IsRegular() || !os.SameFile(st, info) {
		f.Close()
		return nil, errors.New("invalid Tailcat file")
	}
	return f, nil
}
