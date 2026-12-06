//go:build windows

package main

import (
	"log"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

// fatalBox shows the error in a message box (the exe is built without a console window) and exits.
func fatalBox(msg string) {
	log.Print(msg)
	t, _ := syscall.UTF16PtrFromString("MXG — просмотрщик инвертора")
	m, _ := syscall.UTF16PtrFromString(msg)
	syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(m)),
		uintptr(unsafe.Pointer(t)), 0x10) // MB_ICONERROR
	os.Exit(1)
}

// hideWindow keeps adb from flashing console windows.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}

func openBrowser(url string) {
	c := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	c.Start()
}
