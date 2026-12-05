package main

import (
	"fmt"
	"os"
)

func main() {
	const usage = "Usage: shipit [help | version]\n"
	if len(os.Args) == 1 {
		fmt.Print(usage)
		return
	}
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "help", "-h", "--help":
			fmt.Print(usage)
			return
		case "version", "--version":
			fmt.Println("shipit 0.1.0-dev")
			return
		}
	}
	fmt.Fprintln(os.Stderr, "shipit: expected help or version")
	fmt.Fprint(os.Stderr, usage)
	os.Exit(2)
}
