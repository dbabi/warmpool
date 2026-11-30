//go:build !linux

package egress

import (
	"errors"
	"net"
	"time"
)

// peerUID needs SO_PEERCRED; elsewhere tests inject Relay.Peer.
func peerUID(*net.UnixConn) (uint32, error) {
	return 0, errors.New("egress: the peer check needs Linux")
}

func setUserTimeout(*net.TCPConn, time.Duration) {}
