//go:build windows

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// openLogFile opens path for appending. On Windows an open file normally blocks removal of its folder, which keeps a daemon still exiting from letting its temporary state folder be removed; sharing delete lets the folder go while the daemon finishes stopping.
func openLogFile(path string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, windows.FILE_APPEND_DATA|windows.SYNCHRONIZE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), path), nil
}
