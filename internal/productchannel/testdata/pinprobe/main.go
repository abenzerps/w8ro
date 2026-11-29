// Command pinprobe exposes only compile-time public pins for build-isolation tests.
package main

import (
	"fmt"
	"github.com/abenzerps/w8ro/internal/productchannel"
)

func main() {
	for _, pin := range productchannel.PinnedKeys() {
		fmt.Printf("%x\n", pin)
	}
}
