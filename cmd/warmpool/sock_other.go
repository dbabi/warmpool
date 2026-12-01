//go:build !linux

package main

import "errors"

// The isolation check runs on the Linux host; these need its syscalls.

func peerPid(string) (int, error) { return 0, errors.New("SO_PEERCRED needs Linux") }

func socketsInAll(map[uint64]bool) (map[int]int, []int, error) {
	return nil, nil, errors.New("pidfd_getfd needs Linux")
}
