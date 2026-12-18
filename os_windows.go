//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	pDrives  = kernel32.NewProc("GetLogicalDrives")
)

// quiet — без чёрного окна и с пониженным приоритетом
func quiet(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000 | 0x00004000}
}

func roots() []string {
	m, _, _ := pDrives.Call()
	var out []string
	for i := 0; i < 26; i++ {
		if m&(1<<uint(i)) != 0 {
			out = append(out, string(rune('A'+i))+":\\")
		}
	}
	return out
}

func openBrowser(u string) {
	c := exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	quiet(c)
	_ = c.Start()
}
