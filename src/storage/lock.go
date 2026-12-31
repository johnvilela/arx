package storage

import (
	"os"
	"syscall"
)

// ErrLocked is in the error of Lock when another process has the lock: test
// it with errors.Is.
var ErrLocked error = syscall.EWOULDBLOCK

// Lock makes the caller the only owner of the database at path, until it
// closes the file or ends. The lock is on a file next to the database. The
// kernel frees it at the end of the process, also after a kill: an old file
// stops nobody. The commands that the process starts do not get the file.
func Lock(path string) (*os.File, error) {
	file, err := os.OpenFile(path+".lock", os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	// It does not wait for the other owner.
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, &os.PathError{Op: "lock", Path: file.Name(), Err: err}
	}
	return file, nil
}
