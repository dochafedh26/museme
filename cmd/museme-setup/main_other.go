//go:build !windows

package main

import "fmt"

func main() {
	fmt.Println("museme-setup is Windows-only (build with GOOS=windows; see scripts/build-release.sh)")
}
