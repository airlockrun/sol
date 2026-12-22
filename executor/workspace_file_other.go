//go:build !linux

package executor

import "os"

func openWorkspaceFile(string) (*os.File, func() bool, error) {
	return nil, nil, os.ErrInvalid
}
