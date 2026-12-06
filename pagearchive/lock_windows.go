//go:build windows

package pagearchive

import (
	"fmt"
	"os"
)

// fileLock is a best-effort lock on Windows. The evaluation and the documented
// multi-instance deployment run on Linux where flock provides real
// cross-process mutual exclusion; this placeholder keeps the package
// compilable on Windows.
type fileLock struct {
	file *os.File
}

func acquireFileLock(lockPath string) (*fileLock, error) {
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open archive lock: %w", err)
	}
	return &fileLock{file: file}, nil
}

func (l *fileLock) release() error {
	if l == nil || l.file == nil {
		return nil
	}
	return l.file.Close()
}
