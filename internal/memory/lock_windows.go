//go:build windows

package memory

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

const lockfileExclusiveLock = 0x00000002

var (
	windowsKernel32     = syscall.NewLazyDLL("kernel32.dll")
	windowsLockFileEx   = windowsKernel32.NewProc("LockFileEx")
	windowsUnlockFileEx = windowsKernel32.NewProc("UnlockFileEx")
)

// lockDocument uses the Win32 mandatory byte-range lock through the standard
// library. The lock covers the first byte of the persistent .lock file and is
// released by closing the handle if explicit unlocking fails.
func lockDocument(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	handle := syscall.Handle(lock.Fd())
	var overlapped syscall.Overlapped
	result, _, callErr := windowsLockFileEx.Call(
		uintptr(handle),
		uintptr(lockfileExclusiveLock),
		0, 1, 0, uintptr(unsafe.Pointer(&overlapped)),
	)
	if result == 0 {
		lock.Close()
		if callErr != syscall.Errno(0) {
			return nil, callErr
		}
		return nil, errors.New("LockFileEx failed")
	}
	return func() {
		windowsUnlockFileEx.Call(uintptr(handle), 0, 1, 0, uintptr(unsafe.Pointer(&overlapped)))
		lock.Close()
	}, nil
}

// Windows does not support syncing directory handles through os.File.Sync.
// The file itself is fsynced before rename; directory fsync is intentionally a
// no-op so a successful Windows replacement is not reported as failed.
func syncDirectory(string) error {
	return nil
}
