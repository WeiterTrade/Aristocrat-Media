package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Manager держит один основной сервер и, если включено, дополнительные: у каждого свой порт,
// свои папки, пользователи и история. Всё внутри одной программы.

const defaultPort = 8097

type ServerConf struct {
	ID     string
	Name   string
	Port   int
	Domain string
}

type ManagerConf struct {
	Port       int
	Multi      bool
	Servers    []ServerConf
	Domain     string
	HTTPSPort  int
	Backup     *BackupConf
	CatalogURL string
}

type Manager struct {
	mu       sync.Mutex // меняет состав серверов
	cfg      ManagerConf
	dir      string
	main     *App
	ext      map[string]*App
	errs     map[string]string
	portFlag int    // порт из командной строки, 0 — не задан
	note     string // замечание о порте основного сервера
	once     sync.Once
	dom      *domains
	bk       backups
	cat      *Catalog
	newsMu   sync.Mutex
	news     []news
	apps     atomic.Value // []*App — снимок для чтения без замка
}

var errPort = errors.New("порт должен быть числом от 1 до 65535")

func (m *Manager) file() string { return filepath.Join(m.dir, "servers.json") }

func (m *Manager) load() error {
	b, err := os.ReadFile(m.file())
	if os.IsNotExist(err) {
		m.cfg = ManagerConf{Port: defaultPort}
		return nil
	}
	if err == nil {
		err = json.Unmarshal(b, &m.cfg)
	}
	if err != nil {
		return fmt.Errorf("файл servers.json не читается: %v", err)
	}
	if m.cfg.Port < 1 || m.cfg.Port > 65535 {
		m.cfg.Port = defaultPort
	}
	return nil
}

func (m *Manager) save() error {
	b, err := json.MarshalIndent(m.cfg, "", "  ")
	if err != nil {
		return err
	}
	t := m.file() + ".tmp"
	if err := os.WriteFile(t, b, 0o644); err != nil {
		return err
	}
	return os.Rename(t, m.file())
}

func listen(port int) (net.Listener, error) {
	if port < 1 || port > 65535 {
		return nil, errPort
	}
	ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return nil, fmt.Errorf("порт %d занят другой программой", port)
	}
	return fastListener{ln}, nil
}

// newApp открывает базу и запускает фоновую работу одного сервера
func newApp(dir string, m *Manager) (*App, error) {
	st, err := openStore(dir)
	if err != nil {
		return nil, err
	}
	a := &App{st: st, mgr: m, quit: make(chan struct{}), sceneFail: map[string]time.Time{}}
	a.hls = newHLS(a)
	a.sc = &Scanner{a: a}
	go a.every(10*time.Second, func() {
		if err := st.save(); err != nil {
			logf("База не сохранена: %v", err)
		}
	})
	go a.trimCache()
	go a.sc.loop()
	go a.scenesLoop()
	go a.every(10*time.Second, a.pt.clean)
	return a, nil
}

// every повторяет работу, пока сервер не остановлен
func (a *App) every(d time.Duration, f func()) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-a.quit:
			return
		case <-t.C:
			f()
		}
	}
}

func (a *App) stopped() bool {
	select {
	case <-a.quit:
		return true
	default:
		return false
	}
}

func (a *App) serve(ln net.Listener) {
	srv := &http.Server{Handler: a, ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 1 << 18}
	a.srvMu.Lock()
	old := a.srv
	a.srv, a.port = srv, ln.Addr().(*net.TCPAddr).Port
	a.srvMu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	if old != nil {
		// Ответ о смене порта должен успеть дойти
		time.AfterFunc(2*time.Second, func() { _ = old.Close() })
	}
}

func (a *App) getPort() int { a.srvMu.Lock(); defer a.srvMu.Unlock(); return a.port }

// close останавливает сервер; после этого его база на диск больше не пишется
func (a *App) close() {
	a.once.Do(func() {
		close(a.quit)
		a.srvMu.Lock()
		if a.srv != nil {
			_ = a.srv.Close()
		}
		a.srvMu.Unlock()
		a.hls.closeAll()
		if err := a.st.close(); err != nil {
			logf("База не сохранена: %v", err)
		}
	})
}

func (m *Manager) extDir(id string) string { return filepath.Join(m.dir, "servers", id) }

// startExt запускает дополнительный сервер (под замком m.mu)
func (m *Manager) startExt(c ServerConf) error {
	if m.ext[c.ID] != nil {
		return nil
	}
	ln, err := listen(c.Port)
	if err == nil {
		var a *App
		if a, err = newApp(m.extDir(c.ID), m); err == nil {
			a.id = c.ID
			m.ensureAdmins(a)
			a.st.change(false, func(d *Data) { d.Config.ServerName = c.Name })
			a.serve(ln)
			m.ext[c.ID] = a
			m.publish()
			delete(m.errs, c.ID)
			logf("Сервер «%s» работает на порту %d", c.Name, c.Port)
			return nil
		}
		_ = ln.Close()
	}
	m.errs[c.ID] = err.Error()
	logf("Сервер «%s» не запущен: %v", c.Name, err)
	return err
}

// ensureAdmins: в новом сервере сразу есть те же администраторы, что и в основном
func (m *Manager) ensureAdmins(a *App) {
	m.main.st.mu.RLock()
	var l []User
	for _, u := range m.main.st.d.Users {
		if u.Admin && !u.Disabled && u.Pass != "" {
			l = append(l, *u)
		}
	}
	m.main.st.mu.RUnlock()
	a.st.change(false, func(d *Data) {
		if len(d.Users) == 0 {
			for i := range l {
				d.Users[l[i].ID] = &l[i]
			}
		}
	})
}

func (m *Manager) startAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publish()
	if m.cfg.Multi {
		for _, c := range m.cfg.Servers {
			_ = m.startExt(c)
		}
	}
	if err := m.applyDomains(); err != nil {
		logf("%v", err)
	}
}

func (m *Manager) stopExt(id string) {
	if a := m.ext[id]; a != nil {
		delete(m.ext, id)
		m.publish()
		a.close()
	}
}

func (m *Manager) publish() {
	l := []*App{m.main}
	for _, a := range m.ext {
		l = append(l, a)
	}
	m.apps.Store(l)
}

func (m *Manager) app(id string) *App {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ext[id]
}

func (m *Manager) setMulti(on bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg.Multi = on
	if err := m.save(); err != nil {
		return err
	}
	for _, c := range m.cfg.Servers {
		if on {
			_ = m.startExt(c)
		} else {
			m.stopExt(c.ID)
		}
	}
	if err := m.applyDomains(); err != nil {
		logf("%v", err)
	}
	return nil
}

// put создаёт сервер или меняет его имя и порт; id "main" — основной
func (m *Manager) put(id, name string, port int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if name = strings.TrimSpace(name); name == "" {
		return errors.New("нужно название")
	}
	if port < 1 || port > 65535 {
		return errPort
	}
	if id != "main" && port == m.cfg.Port {
		return fmt.Errorf("порт %d уже у основного сервера", port)
	}
	for _, c := range m.cfg.Servers {
		if c.ID != id && c.Port == port {
			return fmt.Errorf("порт %d уже у сервера «%s»", port, c.Name)
		}
	}
	move := func(a *App) error {
		if a.getPort() != port {
			ln, err := listen(port)
			if err != nil {
				return err
			}
			a.serve(ln)
			logf("Сервер «%s» теперь на порту %d", name, port)
		}
		a.st.change(false, func(d *Data) { d.Config.ServerName = name })
		return a.st.save()
	}
	if id == "main" {
		if err := move(m.main); err != nil {
			return err
		}
		m.cfg.Port, m.note = port, ""
		m.mark()
		return m.save()
	}
	if !m.cfg.Multi {
		return errors.New("несколько серверов выключено в настройках")
	}
	for i := range m.cfg.Servers {
		c := &m.cfg.Servers[i]
		if c.ID != id {
			continue
		}
		if a := m.ext[id]; a != nil {
			if err := move(a); err != nil {
				return err
			}
			c.Name, c.Port = name, port
		} else {
			n := ServerConf{ID: id, Name: name, Port: port, Domain: c.Domain}
			if err := m.startExt(n); err != nil {
				return err
			}
			*c = n
			if err := m.applyDomains(); err != nil {
				logf("%v", err)
			}
		}
		return m.save()
	}
	if id != "" {
		return errors.New("сервер не найден")
	}
	c := ServerConf{ID: newID()[:12], Name: name, Port: port}
	if err := m.startExt(c); err != nil {
		delete(m.errs, c.ID)
		return err
	}
	m.cfg.Servers = append(m.cfg.Servers, c)
	return m.save()
}

func (m *Manager) remove(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, c := range m.cfg.Servers {
		if c.ID == id {
			m.stopExt(id)
			m.cfg.Servers = append(append([]ServerConf{}, m.cfg.Servers[:i]...), m.cfg.Servers[i+1:]...)
			delete(m.errs, id)
			_ = m.applyDomains()
			if err := m.save(); err != nil {
				return err
			}
			logf("Сервер «%s» удалён, файлы фильмов не тронуты", c.Name)
			_ = os.RemoveAll(m.extDir(id))
			return nil
		}
	}
	return errors.New("сервер не найден")
}

func (m *Manager) list() M {
	m.main.st.mu.RLock()
	name := m.main.st.d.Config.ServerName
	m.main.st.mu.RUnlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	l := []M{{"id": "main", "name": name, "port": m.main.getPort(), "running": true, "error": m.note, "domain": m.cfg.Domain, "https": m.domainInfo(m.cfg.Domain)}}
	if m.cfg.Multi {
		for _, c := range m.cfg.Servers {
			l = append(l, M{"id": c.ID, "name": c.Name, "port": c.Port, "running": m.ext[c.ID] != nil, "error": m.errs[c.ID], "domain": c.Domain, "https": m.domainInfo(c.Domain)})
		}
	}
	return M{"multi": m.cfg.Multi, "servers": l, "autostart": autostart(), "tray": hasTray, "httpsPort": m.cfg.HTTPSPort}
}

func (m *Manager) domainInfo(d string) M {
	if _, a, _ := cleanDomain(d); a != "" {
		return m.dom.info(a)
	}
	return nil
}

// mark записывает, на каком порту работает программа, — для второго запуска
func (m *Manager) mark() {
	_ = os.WriteFile(filepath.Join(m.dir, "run.json"), []byte(fmt.Sprintf(`{"Port":%d,"ID":"%s"}`, m.main.getPort(), m.main.serverID())), 0o644)
}

func (m *Manager) scanAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.main.sc.start(true)
	for _, a := range m.ext {
		a.sc.start(true)
	}
}

// sessions — просмотры всех серверов программы
func (m *Manager) sessions(me *App, l []*hlsSession) []*hlsSession {
	// Без m.mu: вызывается из просмотра, который остановка сервера как раз ждёт
	apps, _ := m.apps.Load().([]*App)
	for _, a := range apps {
		if a != nil && a != me {
			l = append(l, a.hls.list()...)
		}
	}
	return l
}

func (m *Manager) url() string { return fmt.Sprintf("http://localhost:%d/", m.main.getPort()) }

func (m *Manager) shutdown() { m.stop(nil) }

// restart запускает программу заново
func (m *Manager) restart() {
	if os.Getenv("INVOCATION_ID") != "" { // служба Linux: заново её поднимет systemd
		m.stop(func() { os.Exit(3) })
		return
	}
	m.stop(func() {
		exe, err := os.Executable()
		if err == nil {
			err = exec.Command(exe, "-data", m.dir, "-port", strconv.Itoa(m.portFlag), "-autostart", "-restarted").Start()
		}
		if err != nil {
			logf("Программа не перезапустилась, запустите её ярлыком: %v", err)
		}
	})
}

func (m *Manager) stop(then func()) {
	m.once.Do(func() {
		logf("Программа останавливается")
		trayStop()
		m.mu.Lock()
		for id := range m.ext {
			m.stopExt(id)
		}
		m.main.close()
		_ = os.Remove(filepath.Join(m.dir, "run.json"))
		if then != nil {
			then()
		}
		os.Exit(0)
	})
}

// admin — управление серверами; только на странице основного сервера
func (m *Manager) admin(w http.ResponseWriter, r *http.Request, s []string) {
	id := ""
	if len(s) > 2 {
		id = s[2]
	}
	var b struct {
		ID, Name string
		Port     int
		On       bool
	}
	if r.Method == "POST" {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
	}
	var err error
	switch r.Method + " " + s[1] {
	case "GET servers":
		writeJSON(w, m.list())
		return
	case "POST multi":
		err = m.setMulti(b.On)
	case "POST server":
		err = m.put(b.ID, b.Name, b.Port)
	case "DELETE server":
		err = m.remove(id)
	case "POST domain":
		err = m.setDomain(b.ID, b.Name, b.Port)
	case "POST certificate":
		go m.dom.ensure(true)
	case "POST autostart":
		err = setAutostart(b.On, true)
	case "POST stop":
		w.WriteHeader(204)
		go func() { time.Sleep(300 * time.Millisecond); m.shutdown() }()
		return
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	w.WriteHeader(204)
}
