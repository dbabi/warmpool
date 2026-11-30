//go:build !linux

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "warmpoold needs Linux with KVM")
	os.Exit(1)
}
