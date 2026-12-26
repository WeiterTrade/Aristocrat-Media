// Aristocrat Media — лёгкий медиасервер для Adult Soft. Понимает запросы Jellyfin.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var version = "dev"

// App — один сервер: база, сканер, просмотр и порт
type App struct {
	st    *Store
	sc    *Scanner
	hls   *HLS
	lim   limiter
	qc    quicks
	imp   importer
	mgr   *Manager
	id    string // пусто — основной
	quit  chan struct{}
	once  sync.Once
	srvMu sync.Mutex
	srv   *http.Server
	port  int

	adoptMu   sync.Mutex
	pt        parties
	direct    atomic.Int32 // сколько файлов отдаётся напрямую
	sceneFail map[string]time.Time
	refused   map[string]time.Time
}

// quietLog глушит сообщения о чужих неудачных подключениях: их из интернета тысячи
var quietLog = log.New(io.Discard, "", 0)

var (
	logMu   sync.Mutex
	logFile *os.File
	logMem  []string
)

func logf(f string, v ...any) {
	s := time.Now().Format("2006-01-02 15:04:05 ") + hideKeys(fmt.Sprintf(f, v...))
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

// running ищет уже запущенную программу с этой же папкой данных
func running(dir string) int {
	var v struct {
		Port int
		ID   string
	}
	b, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil || json.Unmarshal(b, &v) != nil || v.Port == 0 {
		return 0
	}
	c := http.Client{Timeout: 5 * time.Second}
	r, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/am/open", v.Port))
	if err != nil {
		return 0
	}
	defer r.Body.Close()
	var o struct{ App, ID string }
	if json.NewDecoder(r.Body).Decode(&o) != nil || o.App != "AristocratMedia" || o.ID != v.ID {
		return 0
	}
	return v.Port
}

func main() {
	port := flag.Int("port", 0, "порт (по умолчанию — из настроек)")
	data := flag.String("data", "", "папка данных")
	auto := flag.Bool("autostart", false, "запуск вместе с Windows: сразу в трей, без окна")
	quit := flag.Bool("quit", false, "остановить работающую программу")
	setAuto := flag.String("set-autostart", "", "on — запускать вместе с Windows в трее, window — с окном, off — не запускать")
	again := flag.Bool("restarted", false, "запуск после восстановления бэкапа")
	catOut := flag.String("build-catalog", "", "собрать каталог фильмов в этот файл (для GitHub)")
	catTime := flag.Duration("build-time", 5*time.Hour, "сколько времени отвести на сборку каталога")
	flag.Parse()
	if *catOut != "" {
		if err := buildCatalog(*catOut, *catTime); err != nil {
			fmt.Printf("::error::%v\n", err) // видно на странице сборки без открытия журнала
			os.Exit(1)
		}
		return
	}
	debug.SetGCPercent(50) // память важнее скорости

	if *setAuto != "" {
		if err := setAutostart(*setAuto != "off", *setAuto != "window"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *data == "" {
		c, err := os.UserConfigDir()
		if err != nil {
			c = "."
		}
		*data = filepath.Join(c, "AristocratMedia")
	}
	if err := os.MkdirAll(*data, 0o755); err != nil {
		alert("Не удалось создать папку данных: " + err.Error())
		os.Exit(1)
	}
	if *again {
		time.Sleep(time.Second)
		for i := 0; i < 60 && running(*data) != 0; i++ {
			time.Sleep(500 * time.Millisecond)
		}
	}
	if p := running(*data); p != 0 {
		base := fmt.Sprintf("http://localhost:%d/", p)
		if *quit {
			r, _ := http.NewRequest("POST", base+"am/quit", nil)
			r.Header.Set("X-Aristocrat-Quit", "1")
			if res, err := http.DefaultClient.Do(r); err == nil {
				res.Body.Close()
			}
			for i := 0; i < 50 && running(*data) != 0; i++ {
				time.Sleep(200 * time.Millisecond)
			}
		} else if !*auto {
			openWindow(base)
		}
		return
	}
	if *quit {
		return
	}

	lf := filepath.Join(*data, "log.txt")
	if fi, err := os.Stat(lf); err == nil && fi.Size() > 5<<20 {
		_ = os.Remove(lf + ".old")
		_ = os.Rename(lf, lf+".old")
	}
	logFile, _ = os.OpenFile(lf, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	fatal := func(err error) {
		logf("Запуск невозможен: %v", err)
		if !*auto {
			alert("Запуск невозможен: " + err.Error())
		}
		os.Exit(1)
	}
	m := &Manager{dir: *data, ext: map[string]*App{}, errs: map[string]string{}, dom: newDomains(*data), portFlag: *port}
	m.cat = newCatalog(m)
	if err := finishRestore(*data); err != nil {
		fatal(err)
	}
	if err := m.load(); err != nil {
		fatal(err)
	}
	want := m.cfg.Port
	if *port != 0 {
		want = *port
	}
	var ln net.Listener
	var err error
	for i := 0; *again && i < 20; i++ { // прежний запуск ещё освобождает порт
		if ln, err = listen(want); err == nil {
			_ = ln.Close()
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	for p := want; p < want+20; p++ { // порт занят — запускаемся на соседнем, чтобы настройки открылись
		used := false
		for _, c := range m.cfg.Servers {
			used = used || c.Port == p
		}
		if used && p != want {
			continue
		}
		if ln, err = listen(p); err == nil {
			if p != want {
				m.note = fmt.Sprintf("Порт %d занят другой программой, поэтому сервер временно работает на порту %d. Adult Soft его не найдёт, пока порт не освободится или вы не выберете другой в настройках.", want, p)
				logf("%s", m.note)
			}
			break
		}
	}
	if err != nil {
		fatal(err)
	}
	if m.main, err = newApp(*data, m); err != nil {
		fatal(err)
	}
	m.main.serve(ln)
	m.mark()
	logf("Aristocrat Media %s, порт %d", version, m.main.getPort())
	if tool("ffmpeg") == "" || tool("ffprobe") == "" {
		logf("Не найден ffmpeg/ffprobe: просмотр на Android и сведения о файлах работать не будут")
	}
	m.startAll()
	go m.cat.loop()
	go m.backupLoop()
	go func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, os.Interrupt, syscall.SIGTERM)
		<-c
		m.shutdown()
	}()
	if !*auto {
		go openWindow(m.url())
	}
	trayRun(m) // на Windows — значок у часов; работает, пока не выбран «Выход»
	select {}
}
