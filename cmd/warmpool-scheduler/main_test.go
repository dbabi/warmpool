package main

import "testing"

func TestParseHosts(t *testing.T) {
	hs, err := parseHosts("a=https://10.0.0.5:18153,b=https://10.0.0.6:18153")
	if err != nil || len(hs) != 2 || hs[0].Name != "a" || hs[1].URL != "https://10.0.0.6:18153" {
		t.Fatalf("%+v %v", hs, err)
	}
	for _, bad := range []string{"", "a", "a=http://10.0.0.5:1", "a=https://", "a=https://10.0.0.5:1/x", "a=10.0.0.5:1"} {
		if _, err := parseHosts(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
