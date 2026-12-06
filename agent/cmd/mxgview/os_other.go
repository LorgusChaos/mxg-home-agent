//go:build !windows

package main

import (
	"log"
	"os/exec"
)

func hideWindow(cmd *exec.Cmd) {}

func fatalBox(msg string) { log.Fatal(msg) }

func openBrowser(url string) {
	exec.Command("xdg-open", url).Start()
}
