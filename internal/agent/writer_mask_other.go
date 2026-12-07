//go:build !linux

package agent

import (
	"errors"
	"os"
)

const writerNonblock = 0

func openWriterMaskedPath(_ *os.Root, _ string, _ int) (*os.File, error) {
	return nil, errors.New("masked writer paths are unsupported on this platform")
}

func writerMaskedUpdate(_ *os.Root, _, _ string, _ os.FileInfo) error {
	return errors.New("masked writer paths are unsupported on this platform")
}
