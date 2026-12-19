//go:build !linux && !windows && !android

package server

import "net"

func peerAllowed(net.Conn) bool { return false }
