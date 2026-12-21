//go:build !windows

package main

import (
	"fmt"

	"museme/internal/version"
)

func main() {
	fmt.Println("museme-tray", version.Version, "is Windows-only")
}
