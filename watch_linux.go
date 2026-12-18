package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// watchDir следит за папкой и вложенными, пока не закроют stop
func watchDir(root string, stop <-chan struct{}, poke func()) error {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	const mask = syscall.IN_CLOSE_WRITE | syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO | syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF
	dirs := map[int32]string{}
	var add func(p string, depth int) error
	add = func(p string, depth int) error {
		wd, err := syscall.InotifyAddWatch(fd, p, mask)
		if err != nil {
			return err
		}
		dirs[int32(wd)] = p
		if depth > 12 {
			return nil
		}
		l, err := os.ReadDir(p)
		if err != nil {
			return nil
		}
		for _, e := range l {
			if e.IsDir() && !skipDirs[strings.ToLower(e.Name())] {
				if err := add(filepath.Join(p, e.Name()), depth+1); errors.Is(err, syscall.ENOSPC) {
					return errors.New("слишком много папок для системы")
				}
			}
		}
		return nil
	}
	if err := add(root, 0); err != nil {
		return err
	}
	buf := make([]byte, 64<<10)
	for {
		select {
		case <-stop:
			return nil
		default:
		}
		n, err := syscall.Read(fd, buf)
		if err == syscall.EAGAIN || err == syscall.EINTR {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
		for o := 0; o+syscall.SizeofInotifyEvent <= n; {
			e := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[o]))
			name := ""
			if e.Len > 0 {
				b := buf[o+syscall.SizeofInotifyEvent : o+syscall.SizeofInotifyEvent+int(e.Len)]
				name = strings.TrimRight(string(b), "\x00")
			}
			o += syscall.SizeofInotifyEvent + int(e.Len)
			p := dirs[e.Wd]
			if e.Mask&syscall.IN_IGNORED != 0 {
				delete(dirs, e.Wd)
				if p == root {
					poke()
					return errors.New("папка пропала")
				}
				continue
			}
			dir := e.Mask&syscall.IN_ISDIR != 0
			if dir && e.Mask&(syscall.IN_CREATE|syscall.IN_MOVED_TO) != 0 && p != "" {
				_ = add(filepath.Join(p, name), 1)
			}
			if dir || e.Mask&syscall.IN_Q_OVERFLOW != 0 || watched(name) {
				poke()
			}
		}
	}
}

// writing — файл ещё копируется
func writing(p string) bool {
	a, err := os.Stat(p)
	if err != nil {
		return false
	}
	time.Sleep(1500 * time.Millisecond)
	b, err := os.Stat(p)
	return err == nil && (a.Size() != b.Size() || a.ModTime() != b.ModTime())
}
