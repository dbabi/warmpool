package fc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

type call struct {
	Method, Path string
	Body         map[string]any
}

func fakeFirecracker(t *testing.T, status int) (*Client, *[]call) {
	t.Helper()
	dir, err := os.MkdirTemp("", "warmpool-fc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "api.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	calls := []call{}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		calls = append(calls, call{r.Method, r.URL.Path, m})
		mu.Unlock()
		if status != http.StatusNoContent {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"fault_message":"bad thing"}`))
			return
		}
		w.WriteHeader(status)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	c := New(sock)
	t.Cleanup(c.Close)
	return c, &calls
}

func TestClientRequests(t *testing.T) {
	c, calls := fakeFirecracker(t, http.StatusNoContent)
	ctx := context.Background()
	steps := []func() error{
		func() error { return c.PutMachineConfig(ctx, MachineConfig{VcpuCount: 1, MemSizeMib: 128}) },
		func() error { return c.PutBootSource(ctx, BootSource{KernelImagePath: "/vmlinux"}) },
		func() error { return c.PutDrive(ctx, Drive{DriveID: "rootfs", PathOnHost: "/r", IsRootDevice: true}) },
		func() error {
			return c.PutNetworkInterface(ctx, NetworkInterface{IfaceID: "eth0", HostDevName: "tap0"})
		},
		func() error { return c.PutVsock(ctx, Vsock{GuestCID: 3, UdsPath: "/v.sock"}) },
		func() error { return c.PutEntropy(ctx) },
		func() error { return c.Start(ctx) },
		func() error { return c.Pause(ctx) },
		func() error { return c.Resume(ctx) },
		func() error {
			return c.CreateSnapshot(ctx, SnapshotCreate{SnapshotType: "Full", SnapshotPath: "/s", MemFilePath: "/m"})
		},
		func() error {
			return c.LoadSnapshot(ctx, SnapshotLoad{SnapshotPath: "/s", MemBackend: MemoryBackend{"Uffd", "/u"}})
		},
	}
	for i, s := range steps {
		if err := s(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	want := []struct{ m, p string }{
		{"PUT", "/machine-config"}, {"PUT", "/boot-source"}, {"PUT", "/drives/rootfs"},
		{"PUT", "/network-interfaces/eth0"}, {"PUT", "/vsock"}, {"PUT", "/entropy"}, {"PUT", "/actions"},
		{"PATCH", "/vm"}, {"PATCH", "/vm"}, {"PUT", "/snapshot/create"}, {"PUT", "/snapshot/load"},
	}
	if len(*calls) != len(want) {
		t.Fatalf("got %d calls", len(*calls))
	}
	for i, w := range want {
		if (*calls)[i].Method != w.m || (*calls)[i].Path != w.p {
			t.Fatalf("call %d: %+v want %v", i, (*calls)[i], w)
		}
	}
	if (*calls)[6].Body["action_type"] != "InstanceStart" || (*calls)[7].Body["state"] != "Paused" {
		t.Fatalf("bodies: %+v", *calls)
	}
	mb := (*calls)[10].Body["mem_backend"].(map[string]any)
	if mb["backend_type"] != "Uffd" || mb["backend_path"] != "/u" {
		t.Fatalf("mem_backend: %+v", mb)
	}
}

func TestClientError(t *testing.T) {
	c, _ := fakeFirecracker(t, http.StatusBadRequest)
	err := c.Start(context.Background())
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 400 || ae.Fault != "bad thing" {
		t.Fatalf("got %v", err)
	}
}

func TestState(t *testing.T) {
	dir, err := os.MkdirTemp("", "warmpool-fc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "api.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/" {
			w.WriteHeader(400)
			return
		}
		_, _ = w.Write([]byte(`{"id":"x","state":"Paused","vmm_version":"1.18.0","app_name":"Firecracker"}`))
	})}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()
	c := New(sock)
	defer c.Close()
	st, err := c.State(context.Background())
	if err != nil || st != "Paused" {
		t.Fatalf("%q %v", st, err)
	}
}
