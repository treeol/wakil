//go:build !linux && !darwin

package agent

import (
	"errors"
	"io/fs"
	"os"
)

func openWriterFile(_ *os.Root, _ string) (*os.File, error) {
	return nil, errors.New("parallel writer filesystem is unsupported on this platform")
}

func writerSingleLink(_ fs.FileInfo) bool { return false }
