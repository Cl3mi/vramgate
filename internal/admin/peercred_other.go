//go:build !linux

package admin

import "net"

// peerUID is not available on this platform.
func peerUID(net.Conn) int { return -1 }
