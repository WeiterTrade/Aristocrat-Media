//go:build !windows

package main

import (
	"errors"
	"os/exec"
)

const hasTray = false

const sendBuffer = 0 // Linux подбирает буфер сам

func quiet(c *exec.Cmd) {}

func roots() []string { return []string{"/"} }

func openWindow(u string) { _ = exec.Command("xdg-open", u).Start() }

func alert(string) {}

func autostart() bool { return false }

func setAutostart(on, tray bool) error { return errors.New("доступно только в Windows") }

func trayRun(*Manager) {}

func trayStop() {}

func trayTell(title, text string) {}
