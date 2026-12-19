//go:build windows

package platform

import "golang.org/x/sys/windows"

func admin() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}
