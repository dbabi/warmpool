//go:build !linux

// Command warmpool-agent runs as PID 1 inside a warmpool guest (Linux only).
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "warmpool-agent runs only inside a Linux guest")
	os.Exit(1)
}
