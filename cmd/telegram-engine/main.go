package main

import (
	"os"

	"github.com/vibeidle/morning-plugin-telegram/internal/cli"
)

func main() {
	os.Exit(cli.Execute())
}
