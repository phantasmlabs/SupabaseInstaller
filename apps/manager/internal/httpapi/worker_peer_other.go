//go:build !linux

package httpapi

import (
	"net"
	"os"
)

func inventoryPeer(net.Conn, os.FileInfo) bool { return false }
