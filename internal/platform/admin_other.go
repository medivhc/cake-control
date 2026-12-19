//go:build !linux && !windows && !android

package platform

func admin() bool { return false }
