package main

import (
	"errors"
	"syscall"
	"unsafe"
)

var pCancelIo = kernel32.NewProc("CancelIoEx")

// watchDir следит за папкой и вложенными, пока не закроют stop
func watchDir(root string, stop <-chan struct{}, poke func()) error {
	p, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return err
	}
	h, err := syscall.CreateFile(p, syscall.FILE_LIST_DIRECTORY, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)
	port, err := syscall.CreateIoCompletionPort(h, 0, 0, 1)
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(port)
	// Память, в которую пишет Windows, должна жить, пока запрос не закончен
	type request struct {
		ov  syscall.Overlapped
		buf [16 << 10]uint32
	}
	r := new(request)
	const mask = syscall.FILE_NOTIFY_CHANGE_FILE_NAME | syscall.FILE_NOTIFY_CHANGE_DIR_NAME | syscall.FILE_NOTIFY_CHANGE_SIZE | syscall.FILE_NOTIFY_CHANGE_LAST_WRITE
	for {
		r.ov = syscall.Overlapped{}
		if err := syscall.ReadDirectoryChanges(h, (*byte)(unsafe.Pointer(&r.buf[0])), uint32(len(r.buf)*4), true, mask, nil, &r.ov, 0); err != nil {
			return err
		}
		var n uint32
		var key uint32
		for {
			var ov *syscall.Overlapped
			err = syscall.GetQueuedCompletionStatus(port, &n, &key, &ov, 500)
			if ov != nil {
				break
			}
			if err != nil && !errors.Is(err, syscall.Errno(syscall.WAIT_TIMEOUT)) {
				break
			}
			select {
			case <-stop:
				_, _, _ = pCancelIo.Call(uintptr(h), uintptr(unsafe.Pointer(&r.ov)))
				_ = syscall.GetQueuedCompletionStatus(port, &n, &key, &ov, 5000)
				return nil
			default:
			}
		}
		if err != nil {
			poke()
			return err
		}
		if n == 0 { // изменений слишком много, список не поместился
			poke()
			continue
		}
		b := unsafe.Slice((*byte)(unsafe.Pointer(&r.buf[0])), len(r.buf)*4)
		for o := uint32(0); o+12 <= n; {
			next := *(*uint32)(unsafe.Pointer(&b[o]))
			l := *(*uint32)(unsafe.Pointer(&b[o+8]))
			if o+12+l > n {
				break
			}
			if l >= 2 && watched(syscall.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Pointer(&b[o+12])), l/2))) {
				poke()
			}
			if next == 0 {
				break
			}
			o += next
		}
	}
}

// writing — файл ещё копируется: другая программа держит его открытым на запись
func writing(path string) bool {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_DELETE, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return errors.Is(err, syscall.Errno(32))
	}
	_ = syscall.CloseHandle(h)
	return false
}
