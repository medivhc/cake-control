//go:build windows

// Package pipe 用 golang.org/x/sys/windows 实现最小 named pipe 监听/拨号，
// 避免为 W-14 引入额外依赖（如 go-winio）。
package pipe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	bufferSize   = 64 * 1024
	waitSliceMS  = 100
	connectRetry = 20
)

// ErrUnsupported 保留跨平台错误名。
var ErrUnsupported = errors.New("pipe: unsupported")

// Listen 创建 named pipe 监听器；SDDL 仅允许 Administrators、LocalSystem
// 以及（服务已安装时可解析的）NT SERVICE\cake-control 完全控制。
func Listen(name string) (net.Listener, error) {
	if !strings.HasPrefix(strings.ToLower(name), `\\.\pipe\`) {
		return nil, fmt.Errorf("pipe: invalid named pipe path %q", name)
	}
	sd, err := windows.SecurityDescriptorFromString(pipeSDDL())
	if err != nil {
		return nil, fmt.Errorf("pipe: build ACL: %w", err)
	}
	return &listener{name: name, sd: sd, closed: make(chan struct{})}, nil
}

func pipeSDDL() string {
	if sid, ok := serviceSID(`NT SERVICE\cake-control`); ok {
		return "D:P(A;;GA;;;BA)(A;;GA;;;" + sid + ")(A;;GA;;;SY)"
	}
	// 服务未安装/无法解析时回退到 Administrators + LocalSystem；不放开给
	// 普通用户或 Everyone。
	return "D:P(A;;GA;;;BA)(A;;GA;;;SY)"
}

func serviceSID(account string) (string, bool) {
	name, err := windows.UTF16PtrFromString(account)
	if err != nil {
		return "", false
	}
	var sidSize, domainSize uint32
	var use uint32
	err = windows.LookupAccountName(nil, name, nil, &sidSize, nil, &domainSize, &use)
	if sidSize == 0 || (err != nil && !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER)) {
		return "", false
	}
	sidBuf := make([]byte, sidSize)
	domainBuf := make([]uint16, domainSize)
	var domain *uint16
	if domainSize > 0 {
		domain = &domainBuf[0]
	}
	err = windows.LookupAccountName(nil, name, (*windows.SID)(unsafe.Pointer(&sidBuf[0])),
		&sidSize, domain, &domainSize, &use)
	if err != nil {
		return "", false
	}
	return (*windows.SID)(unsafe.Pointer(&sidBuf[0])).String(), true
}

type listener struct {
	name   string
	sd     *windows.SECURITY_DESCRIPTOR
	closed chan struct{}
	once   sync.Once
	mu     sync.Mutex
	active windows.Handle
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		select {
		case <-l.closed:
			return nil, net.ErrClosed
		default:
		}
		namep, err := windows.UTF16PtrFromString(l.name)
		if err != nil {
			return nil, err
		}
		sa := windows.SecurityAttributes{
			Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
			SecurityDescriptor: l.sd,
		}
		h, err := windows.CreateNamedPipe(namep,
			uint32(windows.PIPE_ACCESS_DUPLEX),
			uint32(windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT),
			uint32(windows.PIPE_UNLIMITED_INSTANCES),
			bufferSize, bufferSize, 0, &sa)
		if err != nil {
			select {
			case <-l.closed:
				return nil, net.ErrClosed
			default:
			}
			return nil, fmt.Errorf("pipe: create instance: %w", err)
		}
		l.mu.Lock()
		l.active = h
		l.mu.Unlock()

		err = windows.ConnectNamedPipe(h, nil)
		if err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
			_ = windows.CloseHandle(h)
			l.mu.Lock()
			if l.active == h {
				l.active = 0
			}
			l.mu.Unlock()
			select {
			case <-l.closed:
				return nil, net.ErrClosed
			default:
			}
			return nil, fmt.Errorf("pipe: connect: %w", err)
		}
		l.mu.Lock()
		if l.active == h {
			l.active = 0
		}
		l.mu.Unlock()
		select {
		case <-l.closed:
			_ = windows.CloseHandle(h)
			return nil, net.ErrClosed
		default:
		}
		return &pipeConn{h: h, name: l.name}, nil
	}
}

func (l *listener) Close() error {
	l.once.Do(func() {
		close(l.closed)
		// 用一个自连接唤醒阻塞在 ConnectNamedPipe 的 Accept；Accept 会
		// 在看到 closed 后关闭该连接并返回 net.ErrClosed。
		if c, err := Dial(context.Background(), l.name); err == nil {
			_ = c.Close()
			return
		}
		l.mu.Lock()
		h := l.active
		l.mu.Unlock()
		if h != 0 {
			_ = windows.CancelIoEx(h, nil)
		}
	})
	return nil
}

func (l *listener) Addr() net.Addr { return pipeAddr(l.name) }

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// IsPipe 报告连接是否由本包的 named pipe 实现创建。
func IsPipe(c net.Conn) bool {
	_, ok := c.(*pipeConn)
	return ok
}

// Dial 连接 named pipe；短暂忙/尚未创建时按 100ms 等待并尊重 ctx。
func Dial(ctx context.Context, name string) (net.Conn, error) {
	namep, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 0; attempt < connectRetry; attempt++ {
		h, err := windows.CreateFile(namep,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err == nil {
			return &pipeConn{h: h, name: name}, nil
		}
		lastErr = err
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return nil, fmt.Errorf("pipe: dial %s: %w", name, err)
		}
		if errors.Is(err, windows.ERROR_PIPE_BUSY) {
			waitNamedPipe(namep, waitSliceMS)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("pipe: dial %s: %w", name, lastErr)
}

var (
	kernel32      = windows.NewLazySystemDLL("kernel32.dll")
	procWaitNamed = kernel32.NewProc("WaitNamedPipeW")
)

func waitNamedPipe(namep *uint16, ms uint32) {
	_, _, _ = procWaitNamed.Call(uintptr(unsafe.Pointer(namep)), uintptr(ms))
}

type pipeConn struct {
	h    windows.Handle
	name string

	mu     sync.Mutex
	closed bool
}

func (c *pipeConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	var n uint32
	err := windows.ReadFile(c.h, p, &n, nil)
	if err != nil {
		if errors.Is(err, windows.ERROR_BROKEN_PIPE) ||
			errors.Is(err, windows.ERROR_NO_DATA) ||
			errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) ||
			errors.Is(err, windows.ERROR_HANDLE_EOF) {
			return int(n), io.EOF
		}
		return int(n), err
	}
	if n == 0 {
		return 0, io.EOF
	}
	return int(n), nil
}

func (c *pipeConn) Write(p []byte) (int, error) {
	total := 0
	for total < len(p) {
		var n uint32
		err := windows.WriteFile(c.h, p[total:], &n, nil)
		total += int(n)
		if err != nil {
			if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_NO_DATA) {
				return total, io.EOF
			}
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

func (c *pipeConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return windows.CloseHandle(c.h)
}

func (c *pipeConn) LocalAddr() net.Addr  { return pipeAddr(c.name) }
func (c *pipeConn) RemoteAddr() net.Addr { return pipeAddr(c.name) }

// 同步 named pipe 句柄不支持按调用设置 deadline；保持 net.Conn 接口。
func (c *pipeConn) SetDeadline(time.Time) error      { return nil }
func (c *pipeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *pipeConn) SetWriteDeadline(time.Time) error { return nil }
