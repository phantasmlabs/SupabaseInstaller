package httpapi

import (
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Accept=yes sockets are owned and bound by the host's system manager.
func inventoryPeer(conn net.Conn, info os.FileInfo) bool {
	file, ok := info.Sys().(*syscall.Stat_t)
	if !ok || file.Uid != 0 || file.Gid == 0 {
		return false
	}
	c, ok := conn.(*net.UnixConn)
	if !ok {
		return false
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	authorized := false
	err = raw.Control(func(fd uintptr) {
		peer, e := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		authorized = e == nil && peer.Pid == 1 && peer.Uid == 0
	})
	return err == nil && authorized
}
