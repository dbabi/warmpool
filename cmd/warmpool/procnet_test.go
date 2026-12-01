package main

import (
	"slices"
	"testing"
)

// From a session's netns with egress on: the two endpoints listen, one
// relayed connection is established, and an unlistened bound socket is not
// in the file at all.
const procTCP = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 010010AC:46E7 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 31337 1 0000000000000000 100 0 0 10 0
   1: 010010AC:46E8 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 31338 1 0000000000000000 100 0 0 10 0
   2: 010010AC:46E7 020010AC:A1B2 01 00000000:00000000 00:00000000 00000000     0        0 31339 1 0000000000000000 20 4 30 10 -1
`

// From a host: a loopback listener and one on every IPv6 address.
const procTCP6 = `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000000000000:0016 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4242 1 0000000000000000 100 0 0 10 0
   1: 00000000000000000000000001000000:46E6 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4243 1 0000000000000000 100 0 0 10 0
`

func TestListening(t *testing.T) {
	got := listening(procTCP)
	want := []sockEntry{{"172.16.0.1:18151", 31337}, {"172.16.0.1:18152", 31338}}
	if !slices.Equal(got, want) {
		t.Errorf("tcp: %v, want %v", got, want)
	}
	got = listening(procTCP6)
	want = []sockEntry{{"[::]:22", 4242}, {"[::1]:18150", 4243}}
	if !slices.Equal(got, want) {
		t.Errorf("tcp6: %v, want %v", got, want)
	}
	if got := listening("garbage\n   0: zz:1 00000000:0000 0A a b c d e 1\n"); len(got) != 0 {
		t.Errorf("garbage: %v", got)
	}
}

func TestOrphans(t *testing.T) {
	n, err := orphans("sockets: used 290\nTCP: inuse 9 orphan 3 tw 4 alloc 12 mem 2\nUDP: inuse 3 mem 1\n")
	if err != nil || n != 3 {
		t.Fatalf("%d, %v", n, err)
	}
	if _, err := orphans("UDP: inuse 3 mem 1\n"); err == nil {
		t.Fatal("no TCP line accepted")
	}
}

func TestLinkInode(t *testing.T) {
	for l, want := range map[string]uint64{"net:[4026532001]": 4026532001, "socket:[12]": 0, "net:[x]": 0, "/dev/null": 0} {
		got, ok := linkInode(l, "net")
		if got != want || ok != (want != 0) {
			t.Errorf("%q: %d %t", l, got, ok)
		}
	}
	if n, ok := linkInode("socket:[12]", "socket"); !ok || n != 12 {
		t.Errorf("socket: %d %t", n, ok)
	}
}
