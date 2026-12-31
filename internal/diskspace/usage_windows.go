//go:build windows

package diskspace

import "golang.org/x/sys/windows"

func usage(dir string) (Usage, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return Usage{}, err
	}
	var u Usage
	err = windows.GetDiskFreeSpaceEx(p, &u.Free, &u.Total, nil)
	return u, err
}
