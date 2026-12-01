package egress

import (
	"net/url"
	"slices"
	"strings"
	"testing"
)

// gatewayValid is agent-gateway's canary.Valid (internal/canary/canary.go),
// copied: 24 to 512 bytes, all in the URL-safe base64 alphabet. Its
// session.add refuses any key that fails it.
func gatewayValid(c string) bool {
	if len(c) < 24 || len(c) > 512 {
		return false
	}
	for i := 0; i < len(c); i++ {
		if b := c[i]; !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-') {
			return false
		}
	}
	return true
}

func TestMint(t *testing.T) {
	k := Mint()
	if keyPrefix != "sk-ant-"+"api03-" || len(k) != 108 || !strings.HasPrefix(k, keyPrefix) || !strings.HasSuffix(k, "AA") {
		t.Fatalf("minted %d characters, want 108 with the prefix and AA", len(k))
	}
	if strings.Trim(k[len(keyPrefix):], keyAlphabet) != "" {
		t.Fatal("a minted key has a letter outside the alphabet")
	}
	if !gatewayValid(k) {
		t.Fatal("agent-gateway would refuse a minted key")
	}
	if Mint() == Mint() {
		t.Fatal("two mints gave the same key")
	}
	// The copy of Valid agrees with agent-gateway's own vectors
	// (internal/canary/canary_test.go, TestMint).
	for _, bad := range []string{"", "short", strings.Repeat("a", 23), strings.Repeat("a", 513),
		strings.Replace(k, k[20:21], "!", 1), k[:30] + " " + k[31:]} {
		if gatewayValid(bad) {
			t.Errorf("gatewayValid(%q) = true", bad)
		}
	}
	for _, good := range []string{strings.Repeat("a", 24), "ghp_" + strings.Repeat("Z9", 18)} {
		if !gatewayValid(good) {
			t.Errorf("gatewayValid(%q) = false", good)
		}
	}
}

func TestEnv(t *testing.T) {
	k := Mint()
	want := []string{
		"HTTPS_PROXY=http://wp:" + k + "@172.16.0.1:18151",
		"https_proxy=http://wp:" + k + "@172.16.0.1:18151",
		"NO_PROXY=172.16.0.1,127.0.0.1,localhost",
		"no_proxy=172.16.0.1,127.0.0.1,localhost",
		"ANTHROPIC_BASE_URL=http://172.16.0.1:18152/anthropic",
		"ANTHROPIC_API_KEY=" + k,
		"OPENAI_BASE_URL=http://172.16.0.1:18152/openai/v1",
		"OPENAI_API_KEY=" + k,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_UPDATES=1",
	}
	env := Env(k)
	if !slices.Equal(env, want) {
		t.Fatalf("Env:\n%q\nwant\n%q", env, want)
	}
	// The gateway reads the key as the proxy password (Basic auth).
	u, err := url.Parse(strings.TrimPrefix(env[0], "HTTPS_PROXY="))
	if err != nil {
		t.Fatal(err)
	}
	if pw, _ := u.User.Password(); pw != k || u.Host != "172.16.0.1:18151" {
		t.Fatal("the proxy URL does not carry the key as its password")
	}
}
