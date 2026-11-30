package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/dbabi/warmpool/internal/service"
)

// fakeAPI hands out sessions s1, s2, ...; the failAt-th create fails the way
// client.Create does (a non-nil session with no ID).
type fakeAPI struct {
	mu      sync.Mutex
	failAt  int
	created int
	live    map[string]bool
	bad     []string // destroys of sessions that do not exist
}

func (f *fakeAPI) Create(context.Context, string, service.Mode) (*service.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created++
	if f.created == f.failAt {
		return &service.Session{}, errors.New("warmpoold: 503: too many sessions")
	}
	id := fmt.Sprintf("s%d", f.created)
	f.live[id] = true
	return &service.Session{ID: id}, nil
}

func (f *fakeAPI) Destroy(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.live[id] {
		f.bad = append(f.bad, id)
		return errors.New("warmpoold: 404: session not found")
	}
	delete(f.live, id)
	return nil
}

func TestCreateAll(t *testing.T) {
	f := &fakeAPI{live: map[string]bool{}}
	ss, err := createAll(context.Background(), f, 4)
	if err != nil || len(ss) != 4 || len(f.live) != 4 || len(f.bad) != 0 {
		t.Fatalf("sessions %v, err %v, live %v, bad destroys %q", ss, err, f.live, f.bad)
	}
}

func TestCreateAllDestroysCreatedOnFailure(t *testing.T) {
	f := &fakeAPI{failAt: 3, live: map[string]bool{}}
	ss, err := createAll(context.Background(), f, 5)
	if err == nil || ss != nil {
		t.Fatalf("got %v, %v; want an error", ss, err)
	}
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("error %q does not carry the create error", err)
	}
	if len(f.live) != 0 || len(f.bad) != 0 {
		t.Fatalf("left %v running; destroyed missing sessions %q", f.live, f.bad)
	}
}

func TestCheckCreds(t *testing.T) {
	ids := func(uid, gid string) string {
		return "Name:\tfirecracker\nUmask:\t0022\nUid:\t" + uid + "\nGid:\t" + gid + "\nGroups:\t\n"
	}
	all := "30001\t30001\t30001\t30001"
	if err := checkCreds(ids(all, all), 30001); err != nil {
		t.Fatalf("jailed process rejected: %v", err)
	}
	bad := map[string]struct {
		status string
		uid    int
	}{
		"runs as root":            {ids("0\t0\t0\t0", "0\t0\t0\t0"), 30001},
		"daemon reports root":     {ids("0\t0\t0\t0", "0\t0\t0\t0"), 0},
		"daemon reports another":  {ids(all, all), 30002},
		"saved uid kept root":     {ids("30001\t30001\t0\t30001", all), 30001},
		"gid not dropped":         {ids(all, "0\t0\t0\t0"), 30001},
		"short id line":           {ids("30001", all), 30001},
		"no credential lines":     {"Name:\tfirecracker\n", 30001},
		"only a uid line":         {"Uid:\t" + all + "\n", 30001},
		"non-numeric id is wrong": {ids("30001\t30001\t30001\tx", all), 30001},
	}
	for name, c := range bad {
		if err := checkCreds(c.status, c.uid); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
