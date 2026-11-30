package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadColumns(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.csv")
	b := filepath.Join(dir, "b.csv")
	c := filepath.Join(dir, "c.csv")
	_ = os.WriteFile(a, []byte("iter,source,create_ms,exec_ms\n0,warm,1.5,2\n1,warm,2.5,3\n"), 0o644)
	_ = os.WriteFile(b, []byte("iter,source,create_ms,exec_ms\n0,warm,3.5,4\n"), 0o644)
	_ = os.WriteFile(c, []byte("iter,other\n0,1\n"), 0o644)
	cols, n, err := readColumns([]string{a, b})
	if err != nil || n != 3 || len(cols) != 2 || cols["create_ms"][2] != 3.5 {
		t.Fatalf("%v %d %v", cols, n, err)
	}
	if _, _, err := readColumns([]string{a, c}); err == nil {
		t.Fatal("mismatched headers accepted")
	}
	if _, _, err := readColumns(nil); err == nil {
		t.Fatal("no files accepted")
	}
}
