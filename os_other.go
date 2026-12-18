//go:build !windows

package main

import "os/exec"

func quiet(c *exec.Cmd) {}

func roots() []string { return []string{"/"} }

func openBrowser(u string) { _ = exec.Command("xdg-open", u).Start() }
