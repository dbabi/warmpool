package egress

// Mint is adapted from agent-gateway internal/canary/canary.go, Mint
// (github.com/dbabi/agent-gateway, Apache-2.0, same owner), so a session
// key has the shape the gateway mints and canary.Valid accepts.

import (
	"crypto/rand"
	"fmt"
)

// keyPrefix shapes a session key like an Anthropic API key, so secret
// scanners flag it. The literal is split so a scanner reading this file
// sees no key prefix.
const keyPrefix = "sk-ant-" + "api03-"

const keyAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"

// Mint returns a fresh session key: the prefix, 93 letters of the URL-safe
// alphabet from crypto/rand, then "AA", 108 characters in all. 256 is a
// multiple of the 64-letter alphabet, so every letter is equally likely.
// No vendor accepts it: it is the session's placeholder and first canary.
func Mint() string {
	b := make([]byte, 93)
	rand.Read(b) // never fails (crypto/rand, Go 1.24+)
	for i := range b {
		b[i] = keyAlphabet[int(b[i])%len(keyAlphabet)]
	}
	return keyPrefix + string(b) + "AA"
}

// Env is the env that goes in front of each exec's own env
// (docs/design/egress.md, 5.4), so a request can override any of it. The
// key is URL-safe, so it needs no escaping as the proxy password.
func Env(key string) []string {
	proxy := fmt.Sprintf("http://wp:%s@172.16.0.1:%d", key, ProxyPort)
	api := fmt.Sprintf("http://172.16.0.1:%d", APIPort)
	const noProxy = "172.16.0.1,127.0.0.1,localhost"
	return []string{
		"HTTPS_PROXY=" + proxy,
		"https_proxy=" + proxy,
		"NO_PROXY=" + noProxy,
		"no_proxy=" + noProxy,
		"ANTHROPIC_BASE_URL=" + api + "/anthropic",
		"ANTHROPIC_API_KEY=" + key,
		"OPENAI_BASE_URL=" + api + "/openai/v1",
		"OPENAI_API_KEY=" + key,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_UPDATES=1",
	}
}
