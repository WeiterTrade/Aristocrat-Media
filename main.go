// Aristocrat Media — лёгкий медиасервер для Adult Soft. Понимает запросы Jellyfin.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"
)

var version = "dev"

type App struct {
	st  *Store
	sc  *Scanner
	hls *HLS
	lim limiter
	qc  quicks
	imp importer
	off sync.Once
}

var (
	logMu   sync.Mutex
	logFile *os.File
	logMem  []string
)

func logf(f string, v ...any) {
	s := time.Now().Format("2006-01-02 15:04:05 ") + fmt.Sprintf(f, v...)
	logMu.Lock()
	defer logMu.Unlock()
	if logMem = append(logMem, s); len(logMem) > 500 {
		logMem = append([]string{}, logMem[100:]...)
	}
	fmt.Println(s)
	if logFile != nil {
		_, _ = logFile.WriteString(s + "\r\n")
	}
}

func logTail() string { logMu.Lock(); defer logMu.Unlock(); return strings.Join(logMem, "\n") }

func (a *App) shutdown() {
	a.off.Do(func() {
		logf("Сервер останавливается")
		a.hls.closeAll()
		if err := a.st.save(); err != nil {
			logf("База не сохранена: %v", err)
		}
		os.Exit(0)
	})
}

func main() {
	port := flag.Int("port", 8097, "порт")
	data := flag.String("data", "", "папка данных")
	auto := flag.Bool("autostart", false, "запуск вместе с Windows, без окна браузера")
	flag.Parse()
	debug.SetGCPercent(50) // память важнее скорости

	if *data == "" {
		c, err := os.UserConfigDir()
		if err != nil {
			c = "."
		}
		*data = filepath.Join(c, "AristocratMedia")
	}
	_ = os.MkdirAll(*data, 0o755)
	home := fmt.Sprintf("http://localhost:%d/", *port)

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", *port))
	if err != nil {
		// Уже запущен? Тогда просто открываем его страницу
		c := http.Client{Timeout: 5 * time.Second}
		if r, e := c.Get(home + "am/open"); e == nil {
			var v struct{ App string }
			_ = json.NewDecoder(r.Body).Decode(&v)
			r.Body.Close()
			if v.App == "AristocratMedia" {
				if !*auto {
					openBrowser(home)
				}
				return
			}
		}
		_ = os.WriteFile(filepath.Join(*data, "ошибка.txt"), []byte(fmt.Sprintf("Порт %d занят другой программой: %v\r\n", *port, err)), 0o644)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	lf := filepath.Join(*data, "log.txt")
	if fi, err := os.Stat(lf); err == nil && fi.Size() > 5<<20 {
		_ = os.Remove(lf + ".old")
		_ = os.Rename(lf, lf+".old")
	}
	logFile, _ = os.OpenFile(lf, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	st, err := openStore(*data)
	if err != nil {
		logf("Запуск невозможен: %v", err)
		_ = os.WriteFile(filepath.Join(*data, "ошибка.txt"), []byte(err.Error()), 0o644)
		os.Exit(1)
	}
	a := &App{st: st}
	a.hls = newHLS(a)
	a.sc = &Scanner{a: a}
	logf("Aristocrat Media %s, порт %d", version, *port)
	if tool("ffmpeg") == "" || tool("ffprobe") == "" {
		logf("Не найден ffmpeg/ffprobe: просмотр на Android и сведения о файлах работать не будут")
	}
	go func() {
		for range time.Tick(10 * time.Second) {
			if err := st.save(); err != nil {
				logf("База не сохранена: %v", err)
			}
		}
	}()
	go a.trimCache()
	go a.sc.loop()
	go func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM)
		<-c
		a.shutdown()
	}()
	if !*auto {
		go openBrowser(home)
	}
	srv := &http.Server{Handler: a, ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 1 << 18}
	logf("Остановка: %v", srv.Serve(ln))
}
