// Command gate: auth service untuk membuka server dev.
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "pemakaian: gate serve|hash-password|totp-setup")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve", "hash-password", "totp-setup":
		fmt.Fprintf(os.Stderr, "gate %s: belum diimplementasi\n", os.Args[1])
	default:
		fmt.Fprintf(os.Stderr, "subcommand tidak dikenal: %s\n", os.Args[1])
	}
	os.Exit(2)
}
