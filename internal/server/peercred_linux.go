//go:build linux || android

package server

import (
	"net"
	"os"

	"golang.org/x/sys/unix"
)

func peerAllowed(conn net.Conn) bool {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return false
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return false
	}
	var (
		cred    *unix.Ucred
		sockErr error
	)
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil || sockErr != nil || cred == nil {
		return false
	}
	uid := uint32(os.Geteuid())
	return cred.Uid == uid || cred.Uid == 0
}
