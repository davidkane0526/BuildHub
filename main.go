package main

import (
	"os"
	"path/filepath"
	"strings"
)

func main() {
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	code := 0
	switch name {
	case "buildhubd":
		if err := daemon(os.Args[1:]); err != nil {
			code = printError(false, 7, err)
		}
	case "buildhub-gate":
		code = runGate(os.Getenv("SSH_ORIGINAL_COMMAND"))
	default:
		socket, found := os.LookupEnv("BUILDHUB_SOCKET")
		if !found {
			socket = defaultSocket
		}
		code = runCLI(socket, os.Args[1:])
	}
	os.Exit(code)
}
