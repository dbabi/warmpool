package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuarantineTemplate(t *testing.T) {
	m := &Manager{cfg: Config{StateDir: t.TempDir()}}
	mk := func(name, meta string) {
		t.Helper()
		dir := m.cfg.TemplateDir(name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(meta), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mk("broken", "") // what a crash left (#53)
	mk("good", `{"name":"good","vcpus":1,"mem_mib":256}`)
	if moved, err := m.QuarantineTemplate("broken"); err != nil || !moved {
		t.Fatalf("broken: moved %v, %v", moved, err)
	}
	if _, err := os.Stat(m.cfg.TemplateDir("broken")); !os.IsNotExist(err) {
		t.Fatalf("broken template still in place: %v", err)
	}
	ents, _ := os.ReadDir(m.cfg.templatesDir())
	var aside []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".broken-broken-") {
			aside = append(aside, e.Name())
		}
	}
	if len(aside) != 1 {
		t.Fatalf("templates dir: %v, want one .broken-broken-*", ents)
	}
	for _, name := range []string{"good", "missing"} {
		if moved, err := m.QuarantineTemplate(name); err != nil || moved {
			t.Fatalf("%s: moved %v, %v; want it left alone", name, moved, err)
		}
	}
	if ts := m.Templates(); len(ts) != 1 || ts[0].Name != "good" {
		t.Fatalf("Templates() = %+v, want only good (the moved one is hidden)", ts)
	}
}

func TestWriteJSONReplacesAndLeavesNoTemp(t *testing.T) {
	p := filepath.Join(t.TempDir(), "meta.json")
	for _, v := range []map[string]int{{"a": 1}, {"a": 2}} {
		if err := writeJSON(p, v); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(b), `"a": 2`) {
		t.Fatalf("%s %v", b, err)
	}
	if _, err := os.Stat(p + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("writeJSON left its temp file")
	}
}
