package main

import (
	"log"

	// The Chinese catalog makes MyGo's own strings (menus, dialogs, text
	// fields) and the installer Chinese.
	_ "trace.invalid/trace/internal/locales"
	"trace.invalid/trace/internal/shell"
)

func main() {
	if err := shell.Run(); err != nil {
		log.Fatal(err)
	}
}
