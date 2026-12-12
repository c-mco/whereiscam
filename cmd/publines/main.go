// Command publines checks a "not at a pub" lines file against the rules the
// app uses, so a bad file never reaches the publines branch.
//
//	go run ./cmd/publines check publines.txt   # exit 1 and say why if it's not usable
//	go run ./cmd/publines defaults             # print the built-in lines in the file format
package main

import (
	"fmt"
	"io"
	"os"

	"whereis.cam/internal/pub"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, "usage: publines check FILE | publines defaults")
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	switch args[0] {
	case "check":
		if len(args) != 2 {
			return usage()
		}
		data, err := os.ReadFile(args[1])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		set, err := pub.ParseLines(data)
		if err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", args[1], err)
			return 1
		}
		fmt.Fprintf(stdout, "%s is fine: %s\n", args[1], set.Summary())
		return 0
	case "defaults":
		if len(args) != 1 {
			return usage()
		}
		fmt.Fprint(stdout, pub.DefaultLines().Format())
		return 0
	default:
		return usage()
	}
}
