//go:build !windows

package main

import "log"

func fatal(err error) { log.Fatal(err) }

func runDesktopWindow(url string) error { openBrowser(url); return nil }
