//go:build windows

package server

import "errors"

var errWindowsPipeNotImplemented = errors.New("server: W-14 named pipe listener not implemented")
