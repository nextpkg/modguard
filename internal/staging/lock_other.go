//go:build !(darwin || linux || freebsd || netbsd || openbsd || dragonfly)

package staging

import "os"

func tryLockFile(string) (*os.File, bool, error) {
	return nil, false, nil
}

func unlockFile(f *os.File) error {
	if f == nil {
		return nil
	}
	return f.Close()
}
