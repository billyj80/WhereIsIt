//go:build windows

package main

import (
	"fmt"
	"log"
	"syscall"
	"unsafe"

	webview "github.com/webview/webview_go"
)

func runDesktopWindow(url string) error {
	w := webview.New(false)
	if w == nil {
		return fmt.Errorf("could not create the Windows WebView2 window; install the Microsoft Edge WebView2 Runtime")
	}
	defer w.Destroy()
	w.SetTitle("WhereIsIt?")
	w.SetSize(1440, 900, webview.HintNone)
	w.Navigate(url)
	w.Run()
	return nil
}

// fatal shows startup errors in a message box, as the app has no console.
func fatal(err error) {
	text, _ := syscall.UTF16PtrFromString(err.Error())
	title, _ := syscall.UTF16PtrFromString("WhereIsIt?")
	const iconError = 0x10
	syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW").Call(0,
		uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(title)), iconError)
	log.Fatal(err)
}
