// Command vramgate serves local models from GPU memory behind an
// OpenAI-compatible API.
package main

import (
	"fmt"
	"os"
)

var version = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println(version)
		return
	}
	fmt.Fprintln(os.Stderr, "usage: vramgate version")
	os.Exit(2)
}
