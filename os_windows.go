//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const hasTray = true

const sendBuffer = 4 << 20

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")

	pDrives      = kernel32.NewProc("GetLogicalDrives")
	pModule      = kernel32.NewProc("GetModuleHandleW")
	pRegister    = user32.NewProc("RegisterClassExW")
	pCreate      = user32.NewProc("CreateWindowExW")
	pDefProc     = user32.NewProc("DefWindowProcW")
	pGetMsg      = user32.NewProc("GetMessageW")
	pTranslate   = user32.NewProc("TranslateMessage")
	pDispatch    = user32.NewProc("DispatchMessageW")
	pPost        = user32.NewProc("PostMessageW")
	pRegMsg      = user32.NewProc("RegisterWindowMessageW")
	pLoadImage   = user32.NewProc("LoadImageW")
	pLoadIcon    = user32.NewProc("LoadIconW")
	pMetrics     = user32.NewProc("GetSystemMetrics")
	pMenu        = user32.NewProc("CreatePopupMenu")
	pAppend      = user32.NewProc("AppendMenuW")
	pTrack       = user32.NewProc("TrackPopupMenu")
	pDestroyMenu = user32.NewProc("DestroyMenu")
	pDefItem     = user32.NewProc("SetMenuDefaultItem")
	pForeground  = user32.NewProc("SetForegroundWindow")
	pCursor      = user32.NewProc("GetCursorPos")
	pMsgBox      = user32.NewProc("MessageBoxW")
	pNotify      = shell32.NewProc("Shell_NotifyIconW")
	pRegGet      = advapi32.NewProc("RegGetValueW")
	pRegSet      = advapi32.NewProc("RegSetKeyValueW")
	pRegDel      = advapi32.NewProc("RegDeleteKeyValueW")
)

func u16(s string) *uint16 {
	p, err := syscall.UTF16PtrFromString(strings.ReplaceAll(s, "\x00", ""))
	if err != nil {
		p, _ = syscall.UTF16PtrFromString("")
	}
	return p
}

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

// openWindow открывает страницу отдельным окном, без адресной строки; если не вышло — обычным браузером
func openWindow(u string) {
	for _, rel := range []string{`Google\Chrome\Application\chrome.exe`, `Microsoft\Edge\Application\msedge.exe`} {
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramW6432", "LocalAppData"} {
			d := os.Getenv(env)
			if d == "" {
				continue
			}
			if p := filepath.Join(d, rel); exists(p) {
				if exec.Command(p, "--app="+u, "--window-size=1240,860").Start() == nil {
					return
				}
			}
		}
	}
	c := exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	_ = c.Start()
}

func alert(s string) {
	_, _, _ = pMsgBox.Call(0, uintptr(unsafe.Pointer(u16(s))), uintptr(unsafe.Pointer(u16("Aristocrat Media"))), 0x10)
}

// ---------- Запуск вместе с Windows ----------

const (
	hkcu   = 0x80000001
	runKey = `Software\Microsoft\Windows\CurrentVersion\Run`
	runVal = "AristocratMedia"
)

func runValue() string {
	var buf [1024]uint16
	n := uint32(len(buf) * 2)
	r, _, _ := pRegGet.Call(hkcu, uintptr(unsafe.Pointer(u16(runKey))), uintptr(unsafe.Pointer(u16(runVal))), 2, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n)))
	if r != 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:])
}

func autostart() bool { return runValue() != "" }

func setAutostart(on, tray bool) error {
	k, v := uintptr(unsafe.Pointer(u16(runKey))), uintptr(unsafe.Pointer(u16(runVal)))
	if !on {
		if r, _, _ := pRegDel.Call(hkcu, k, v); r != 0 && r != 2 {
			return fmt.Errorf("автозапуск не выключен (ошибка %d)", r)
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	s := `"` + exe + `"`
	if tray {
		s += " -autostart"
	}
	b, err := syscall.UTF16FromString(s)
	if err != nil {
		return err
	}
	if r, _, _ := pRegSet.Call(hkcu, k, v, 1, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)*2)); r != 0 {
		return fmt.Errorf("автозапуск не включён (ошибка %d)", r)
	}
	return nil
}

// ---------- Значок у часов ----------

type notifyData struct {
	size           uint32
	hwnd           uintptr
	id, flags, msg uint32
	icon           uintptr
	tip            [128]uint16
	state, mask    uint32
	info           [256]uint16
	version        uint32
	title          [64]uint16
	infoFlags      uint32
	guid           [16]byte
	balloon        uintptr
}

type wndClass struct {
	size, style               uint32
	proc                      uintptr
	clsExtra, wndExtra        int32
	inst, icon, cursor, brush uintptr
	menu, name                *uint16
	iconSm                    uintptr
}

type point struct{ x, y int32 }

type winMsg struct {
	hwnd    uintptr
	msg     uint32
	w, l    uintptr
	time    uint32
	pt      point
	private uint32
}

const (
	wmTray = 0x8001
	wmQuit = 0x8002
)

var trayIcon uintptr
var trayWnd uintptr // окно значка; читается из других потоков через atomic

func trayStop() {
	if h := atomic.LoadUintptr(&trayWnd); h != 0 {
		n := notifyData{hwnd: h, id: 1}
		n.size = uint32(unsafe.Sizeof(n))
		_, _, _ = pNotify.Call(2, uintptr(unsafe.Pointer(&n)))
	}
}

// trayTell — уведомление у часов
func trayTell(title, text string) {
	h := atomic.LoadUintptr(&trayWnd)
	if h == 0 {
		return
	}
	n := notifyData{hwnd: h, id: 1, flags: 0x10, infoFlags: 4, balloon: atomic.LoadUintptr(&trayIcon)}
	n.size = uint32(unsafe.Sizeof(n))
	put := func(to []uint16, s string) {
		u := syscall.StringToUTF16(strings.ReplaceAll(s, "\x00", ""))
		if len(u) > len(to) {
			u = append(u[:len(to)-2:len(to)-2], '…', 0)
		}
		copy(to, u)
	}
	put(n.info[:], text)
	put(n.title[:], title)
	if r, _, _ := pNotify.Call(1, uintptr(unsafe.Pointer(&n))); r == 0 {
		logf("Уведомление у часов не показано")
	}
}

func trayRun(m *Manager) {
	runtime.LockOSThread()
	inst, _, _ := pModule.Call(0)
	cls := u16("AristocratMediaTray")
	created, _, _ := pRegMsg.Call(uintptr(unsafe.Pointer(u16("TaskbarCreated"))))

	var n notifyData
	n.size = uint32(unsafe.Sizeof(n))
	n.id, n.flags, n.msg = 1, 7, wmTray
	copy(n.tip[:], syscall.StringToUTF16("Aristocrat Media — сервер работает"))
	if exe, err := os.Executable(); err == nil {
		cx, _, _ := pMetrics.Call(49)
		cy, _, _ := pMetrics.Call(50)
		n.icon, _, _ = pLoadImage.Call(0, uintptr(unsafe.Pointer(u16(filepath.Join(filepath.Dir(exe), "app.ico")))), 1, cx, cy, 0x10)
	}
	if n.icon == 0 {
		n.icon, _, _ = pLoadIcon.Call(0, 32512)
	}
	atomic.StoreUintptr(&trayIcon, n.icon)
	add := func() bool {
		r, _, _ := pNotify.Call(0, uintptr(unsafe.Pointer(&n)))
		return r != 0
	}

	var clicked time.Time
	proc := syscall.NewCallback(func(h, msg, w, l uintptr) uintptr {
		switch {
		case msg == wmTray:
			switch l & 0xFFFF {
			case 0x0405: // щелчок по уведомлению
				go openWindow(m.url())
			case 0x0202: // щелчок; двойной не должен открыть два окна
				if time.Since(clicked) > time.Second {
					clicked = time.Now()
					go openWindow(m.url())
				}
			case 0x0205: // правая кнопка
				trayMenu(m, h)
			}
			return 0
		case created != 0 && msg == created: // Проводник перезапустился
			add()
			return 0
		case msg == 0x0011: // Windows завершает работу
			return 1
		case msg == 0x0016 && w != 0:
			_ = m.main.st.save()
			return 0
		}
		r, _, _ := pDefProc.Call(h, msg, w, l)
		return r
	})
	wc := wndClass{proc: proc, inst: inst, name: cls}
	wc.size = uint32(unsafe.Sizeof(wc))
	_, _, _ = pRegister.Call(uintptr(unsafe.Pointer(&wc)))
	h, _, _ := pCreate.Call(0, uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(u16("Aristocrat Media"))), 0, 0, 0, 0, 0, 0, 0, inst, 0)
	if h == 0 {
		logf("Значок у часов не создан, сервер работает без него")
		return
	}
	n.hwnd = h
	atomic.StoreUintptr(&trayWnd, h)
	if !add() {
		logf("Панель задач ещё не готова, значок появится вместе с ней")
	}
	var g winMsg
	for {
		r, _, _ := pGetMsg.Call(uintptr(unsafe.Pointer(&g)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		_, _, _ = pTranslate.Call(uintptr(unsafe.Pointer(&g)))
		_, _, _ = pDispatch.Call(uintptr(unsafe.Pointer(&g)))
	}
}

func trayMenu(m *Manager, h uintptr) {
	menu, _, _ := pMenu.Call()
	if menu == 0 {
		return
	}
	defer pDestroyMenu.Call(menu)
	item := func(id, flags uintptr, s string) {
		_, _, _ = pAppend.Call(menu, flags, id, uintptr(unsafe.Pointer(u16(s))))
	}
	on := autostart()
	item(1, 0, "Открыть Aristocrat Media")
	_, _, _ = pDefItem.Call(menu, 1, 0)
	item(2, 0, "Сканировать библиотеку")
	item(0, 0x800, "")
	f := uintptr(0)
	if on {
		f = 8
	}
	item(3, f, "Запускать вместе с Windows")
	item(4, 0, "Папка с данными и журналом")
	item(0, 0x800, "")
	item(5, 0, "Выход (остановить сервер)")
	var p point
	_, _, _ = pCursor.Call(uintptr(unsafe.Pointer(&p)))
	_, _, _ = pForeground.Call(h) // иначе меню не закроется щелчком мимо
	r, _, _ := pTrack.Call(menu, 0x0100|0x0002, uintptr(p.x), uintptr(p.y), 0, h, 0)
	_, _, _ = pPost.Call(h, 0, 0, 0)
	switch r {
	case 1:
		go openWindow(m.url())
	case 2:
		go m.scanAll()
	case 3:
		if err := setAutostart(!on, true); err != nil {
			logf("%v", err)
		}
	case 4:
		_ = exec.Command("explorer.exe", m.dir).Start()
	case 5:
		go m.shutdown()
	}
}
