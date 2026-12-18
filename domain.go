package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Свой домен: общий порт HTTPS на все серверы программы, нужный сервер выбирается по имени.

type certState struct {
	cert  *tls.Certificate
	until time.Time
	err   string
	busy  bool
	next  time.Time // раньше этого сами не пробуем: у Let's Encrypt строгие ограничения
}

type domains struct {
	dir string

	mu        sync.Mutex
	apps      map[string]*App // домен → сервер
	certs     map[string]*certState
	tokens    map[string]string
	challenge map[string]*tls.Certificate
	port      int
	https     *http.Server
	http      *http.Server
	note      string
	issue     sync.Mutex // сертификаты получаем по одному
	loop      sync.Once
}

func newDomains(dir string) *domains {
	return &domains{dir: filepath.Join(dir, "certs"), apps: map[string]*App{}, certs: map[string]*certState{}, tokens: map[string]string{}, challenge: map[string]*tls.Certificate{}}
}

// ---------- Имя домена ----------

// punycode: «кино.рф» → «xn--h1aghj.xn--p1ai» (RFC 3492)
func punycode(label string) string {
	var out []byte
	in := []rune(label)
	for _, c := range in {
		if c < 128 {
			out = append(out, byte(c))
		}
	}
	if len(out) == len(in) {
		return label
	}
	b := len(out)
	h := b
	if b > 0 {
		out = append(out, '-')
	}
	n, delta, bias := rune(128), 0, 72
	for h < len(in) {
		m := rune(0x7fffffff)
		for _, c := range in {
			if c >= n && c < m {
				m = c
			}
		}
		delta += int(m-n) * (h + 1)
		n = m
		for _, c := range in {
			if c < n {
				delta++
			}
			if c != n {
				continue
			}
			q := delta
			for k := 36; ; k += 36 {
				t := k - bias
				if t < 1 {
					t = 1
				} else if t > 26 {
					t = 26
				}
				d := q
				if q >= t {
					d = t + (q-t)%(36-t)
				}
				if d < 26 {
					out = append(out, byte('a'+d))
				} else {
					out = append(out, byte('0'+d-26))
				}
				if q < t {
					break
				}
				q = (q - t) / (36 - t)
			}
			d := delta / 2
			if h == b {
				d = delta / 700
			}
			d += d / (h + 1)
			k := 0
			for ; d > 455; k += 36 {
				d /= 35
			}
			bias = k + 36*d/(d+38)
			delta = 0
			h++
		}
		delta++
		n++
	}
	return "xn--" + string(out)
}

// cleanDomain разбирает то, что ввёл человек: «https://Кино.рф/» → «кино.рф» и его запись для сети
func cleanDomain(s string) (show, ascii string, err error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/:?#"); i >= 0 {
		s = s[:i]
	}
	s = strings.Trim(s, ".")
	if s == "" {
		return "", "", nil
	}
	bad := errors.New("неправильный домен. Пример: kino.example.com")
	l := strings.Split(s, ".")
	if len(l) < 2 || net.ParseIP(s) != nil {
		return "", "", bad
	}
	for i, x := range l {
		p := punycode(x)
		if p == "" || len(p) > 63 || p[0] == '-' || p[len(p)-1] == '-' {
			return "", "", bad
		}
		for _, c := range p {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", "", bad
			}
		}
		l[i] = p
	}
	if ascii = strings.Join(l, "."); len(ascii) > 253 {
		return "", "", bad
	}
	return s, ascii, nil
}

// ---------- Порты 80 и HTTPS ----------

func hostOnly(h string) string {
	if x, _, err := net.SplitHostPort(h); err == nil {
		h = x
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

// apply приводит порты и сертификаты в соответствие со списком доменов
func (d *domains) apply(apps map[string]*App, port int) error {
	d.mu.Lock()
	d.apps = apps
	var old []*http.Server
	defer func() {
		for _, s := range old {
			_ = s.Close()
		}
	}()
	if len(apps) == 0 {
		old = append(old, d.https, d.http)
		d.https, d.http, d.port, d.note = nil, nil, 0, ""
		d.mu.Unlock()
		k := old[:0]
		for _, s := range old {
			if s != nil {
				k = append(k, s)
			}
		}
		old = k
		return nil
	}
	var fail error
	if d.https == nil || d.port != port {
		ln, err := listen(port)
		if err != nil {
			fail = fmt.Errorf("HTTPS: %v, укажите другой, например 8443", err)
		} else {
			if d.https != nil {
				prev := d.https
				time.AfterFunc(2*time.Second, func() { _ = prev.Close() })
			}
			d.https = &http.Server{Handler: http.HandlerFunc(d.serve), ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 1 << 18,
				TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: d.pick, NextProtos: []string{"h2", "http/1.1", "acme-tls/1"}}, ErrorLog: quietLog}
			d.port = port
			go func(s *http.Server) { _ = s.ServeTLS(ln, "", "") }(d.https)
			logf("HTTPS работает на порту %d", port)
		}
	}
	d.mu.Unlock()
	d.open80()
	for h := range apps {
		d.load(h)
	}
	go d.ensure(false)
	d.loop.Do(func() {
		go func() {
			for range time.Tick(time.Hour) {
				d.open80()
				d.ensure(false)
			}
		}()
	})
	return fail
}

// open80: порт 80 нужен для проверки домена и перехода с http на https. Занят — не беда
func (d *domains) open80() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.http != nil || len(d.apps) == 0 {
		return
	}
	ln, err := listen(httpPort)
	if err != nil {
		d.note = fmt.Sprintf("Порт %d занят другой программой", httpPort)
		return
	}
	d.note = ""
	d.http = &http.Server{Handler: http.HandlerFunc(d.plain), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 20 * time.Second, ErrorLog: quietLog}
	go func(s *http.Server) { _ = s.Serve(ln) }(d.http)
}

var httpPort = 80 // другой — только в проверках

func (d *domains) plain(w http.ResponseWriter, r *http.Request) {
	h := hostOnly(r.Host)
	d.mu.Lock()
	tok := d.tokens[strings.TrimPrefix(r.URL.Path, "/.well-known/acme-challenge/")]
	c := d.certs[h]
	ready := d.apps[h] != nil && c != nil && c.cert != nil
	port := d.port
	d.mu.Unlock()
	switch {
	case strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/"):
		if tok == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte(tok))
	case ready:
		http.Redirect(w, r, httpsURL(h, port)+strings.TrimPrefix(r.URL.RequestURI(), "/"), http.StatusTemporaryRedirect)
	default:
		http.NotFound(w, r)
	}
}

func httpsURL(h string, port int) string {
	if port != 443 {
		h = fmt.Sprintf("%s:%d", h, port)
	}
	return "https://" + h + "/"
}

func (d *domains) serve(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	a := d.apps[hostOnly(r.Host)]
	d.mu.Unlock()
	if a == nil {
		http.Error(w, "неизвестный домен", http.StatusMisdirectedRequest)
		return
	}
	a.ServeHTTP(w, r)
}

func (d *domains) pick(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
	n := hostOnly(h.ServerName)
	d.mu.Lock()
	defer d.mu.Unlock()
	if contains(h.SupportedProtos, "acme-tls/1") {
		if c := d.challenge[n]; c != nil {
			return c, nil
		}
	}
	if c := d.certs[n]; c != nil && c.cert != nil && d.apps[n] != nil {
		return c.cert, nil
	}
	return nil, errors.New("нет сертификата")
}

// ---------- Сертификаты ----------

func (d *domains) load(h string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.certs[h] != nil {
		return
	}
	s := &certState{}
	d.certs[h] = s
	c, err := tls.LoadX509KeyPair(filepath.Join(d.dir, h+".crt"), filepath.Join(d.dir, h+".key"))
	if err != nil {
		return
	}
	if leaf, err := x509.ParseCertificate(c.Certificate[0]); err == nil && time.Now().Before(leaf.NotAfter) {
		s.cert, s.until = &c, leaf.NotAfter
	}
}

// ensure получает и продлевает сертификаты. force — по кнопке, без ожидания
func (d *domains) ensure(force bool) {
	d.issue.Lock()
	defer d.issue.Unlock()
	d.mu.Lock()
	var todo []string
	for h := range d.apps {
		if c := d.certs[h]; c != nil && (c.cert == nil || time.Until(c.until) < 30*24*time.Hour) && (force || time.Now().After(c.next)) {
			todo = append(todo, h)
		}
	}
	d.mu.Unlock()
	for _, h := range todo {
		d.state(h, func(c *certState) { c.busy = true })
		err := d.issueFor(h)
		d.state(h, func(c *certState) {
			c.busy, c.err = false, ""
			if err != nil {
				c.err, c.next = err.Error(), time.Now().Add(6*time.Hour)
				logf("Сертификат для %s не получен: %v", h, err)
			}
		})
	}
}

func (d *domains) state(h string, f func(*certState)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c := d.certs[h]; c != nil {
		f(c)
	}
}

var lookup = net.LookupHost

func (d *domains) issueFor(h string) error {
	// Сначала проверяем сами: у Let's Encrypt число неудачных попыток ограничено
	if ips, err := lookup(h); err != nil || len(ips) == 0 {
		return errors.New("домен пока никуда не указывает. У регистратора добавьте для него запись A с IP сервера; она начинает работать не сразу, иногда через несколько часов")
	}
	d.open80()
	d.mu.Lock()
	kind := "http-01"
	if d.http == nil {
		if d.https == nil || d.port != 443 {
			d.mu.Unlock()
			return errors.New("порт 80 занят другой программой, а он нужен для проверки домена. Освободите его хотя бы на время получения сертификата")
		}
		kind = "tls-alpn-01"
	}
	d.mu.Unlock()
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		return err
	}
	key, err := d.account()
	if err != nil {
		return err
	}
	crt, k, err := d.obtain(key, h, kind)
	if err != nil {
		return err
	}
	pair, err := tls.X509KeyPair(crt, k)
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(d.dir, h+".key"), k, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(d.dir, h+".crt"), crt, 0o644); err != nil {
		return err
	}
	d.state(h, func(c *certState) { c.cert, c.until = &pair, leaf.NotAfter })
	logf("Получен сертификат для %s, действует до %s", h, leaf.NotAfter.Format("02.01.2006"))
	return nil
}

func (d *domains) account() (*ecdsa.PrivateKey, error) {
	p := filepath.Join(d.dir, "account.pem")
	if b, err := os.ReadFile(p); err == nil {
		if blk, _ := pem.Decode(b); blk != nil {
			if k, err := x509.ParseECPrivateKey(blk.Bytes); err == nil {
				return k, nil
			}
		}
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	kb, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		return nil, err
	}
	return k, os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
}

// info — состояние домена для страницы настроек
func (d *domains) info(h string) M {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.certs[h]
	if c == nil {
		return nil
	}
	r := M{"ready": c.cert != nil && d.https != nil, "busy": c.busy, "error": c.err, "url": httpsURL(h, d.port)}
	if c.cert != nil {
		r["until"] = c.until.Unix()
	}
	if d.https == nil {
		r["error"] = "Порт HTTPS занят другой программой, укажите другой, например 8443"
	}
	return r
}

// ---------- Настройка ----------

// applyDomains — под замком m.mu
func (m *Manager) applyDomains() error {
	apps := map[string]*App{}
	if _, a, _ := cleanDomain(m.cfg.Domain); a != "" {
		apps[a] = m.main
	}
	for _, c := range m.cfg.Servers {
		if _, a, _ := cleanDomain(c.Domain); a != "" && m.ext[c.ID] != nil {
			apps[a] = m.ext[c.ID]
		}
	}
	if m.cfg.HTTPSPort == 0 {
		m.cfg.HTTPSPort = 443
		if len(apps) > 0 { // 443 часто уже занят, например Aristocrat NET
			for _, p := range []int{443, 8443, 8444} {
				if ln, err := listen(p); err == nil {
					_ = ln.Close()
					m.cfg.HTTPSPort = p
					break
				}
			}
		}
	}
	return m.dom.apply(apps, m.cfg.HTTPSPort)
}

func (m *Manager) setDomain(id, domain string, port int) error {
	show, ascii, err := cleanDomain(domain)
	if err != nil {
		return err
	}
	if port != 0 && (port < 1 || port > 65535) {
		return errPort
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	was := m.cfg
	was.Servers = append([]ServerConf{}, m.cfg.Servers...)
	ok := id == "main"
	check := func(other, d string) error {
		if _, a, _ := cleanDomain(d); ascii != "" && other != id && a == ascii {
			return errors.New("этот домен уже у другого сервера")
		}
		return nil
	}
	if err := check("main", m.cfg.Domain); err != nil {
		return err
	}
	for i := range m.cfg.Servers {
		c := &m.cfg.Servers[i]
		if err := check(c.ID, c.Domain); err != nil {
			return err
		}
		if c.ID == id {
			c.Domain, ok = show, true
		}
	}
	if !ok {
		return errors.New("сервер не найден")
	}
	if id == "main" {
		m.cfg.Domain = show
	}
	for _, c := range m.cfg.Servers {
		if port == c.Port {
			m.cfg = was
			return fmt.Errorf("порт %d уже у сервера «%s»", port, c.Name)
		}
	}
	if port == m.cfg.Port {
		m.cfg = was
		return fmt.Errorf("порт %d уже у основного сервера", port)
	}
	m.cfg.HTTPSPort = port
	if err := m.applyDomains(); err != nil {
		m.cfg = was
		_ = m.applyDomains()
		return err
	}
	return m.save()
}
