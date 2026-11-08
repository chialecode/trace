package main

import (
	"log"

	"trace.invalid/trace/internal/shell"
)

func main() {
	if err := shell.Run(); err != nil {
		log.Fatal(err)
	}
}
