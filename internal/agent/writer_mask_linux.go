//go:build linux

package agent

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const writerNonblock = unix.O_NONBLOCK

func openWriterMaskedPath(root *os.Root, path string, flags int) (*os.File, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fd, err := unix.Openat2(int(f.Fd()), path, &unix.OpenHow{
		Flags:   uint64(flags | unix.O_NOFOLLOW | unix.O_CLOEXEC),
		Resolve: unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func writerMaskedUpdate(root *os.Root, path, staged string, parentInfo os.FileInfo) error {
	rootFile, err := root.Open(".")
	if err != nil {
		return err
	}
	defer rootFile.Close()

	dir := filepath.ToSlash(filepath.Dir(path))
	destFd := int(rootFile.Fd())
	if dir != "." {
		parentFile, err := openWriterMaskedPath(root, dir, os.O_RDONLY|unix.O_DIRECTORY)
		if err != nil {
			return err
		}
		defer parentFile.Close()
		info, err := parentFile.Stat()
		if err != nil {
			return err
		}
		if parentInfo == nil || !info.IsDir() || !os.SameFile(info, parentInfo) {
			return fmt.Errorf("masked writer parent %q changed", dir)
		}
		destFd = int(parentFile.Fd())
	}
	base := filepath.Base(path)
	if staged == "" {
		return unix.Unlinkat(destFd, base, 0)
	}
	stageDir, err := openWriterMaskedPath(root, filepath.Dir(staged), os.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer stageDir.Close()
	return unix.Renameat(int(stageDir.Fd()), filepath.Base(staged), destFd, base)
}
