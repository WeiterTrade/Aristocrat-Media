package main

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed web.html
var webPage []byte

//go:embed web/hls.min.js.gz
var hlsJS []byte

func (a *App) page(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "HEAD" {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/hls.js") {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(hlsJS)
		} else if z, err := gzip.NewReader(bytes.NewReader(hlsJS)); err == nil {
			_, _ = io.Copy(w, z)
		}
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; media-src 'self' blob:; worker-src 'self' blob:; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline' https://www.gstatic.com; frame-ancestors 'none'")
	_, _ = w.Write(webPage)
}

// local — запрос с этого же компьютера, не через прокси и не с чужой страницы
func local(r *http.Request) bool {
	ip := net.ParseIP(clientIP(r))
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	for _, h := range []string{"X-Forwarded-For", "X-Real-Ip", "Forwarded", "Via"} {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "[::1]"
}

func isJSON(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/json")
}

func (a *App) adminPublic(w http.ResponseWriter, r *http.Request, low string) bool {
	switch low {
	case "am/state":
		a.st.mu.RLock()
		setup := len(a.st.d.Users) == 0
		a.st.mu.RUnlock()
		writeJSON(w, M{"setup": setup, "local": local(r), "version": version})
		return true
	case "am/open": // второй запуск программы: просто показать окно
		writeJSON(w, M{"app": "AristocratMedia", "id": a.serverID()})
		return true
	case "am/quit": // из установщика; с чужой страницы такой заголовок не отправить
		if a.mgr == nil || a.id != "" || r.Method != "POST" || !local(r) || r.Header.Get("X-Aristocrat-Quit") == "" {
			http.Error(w, "forbidden", 403)
			return true
		}
		w.WriteHeader(204)
		go func() { time.Sleep(200 * time.Millisecond); a.mgr.shutdown() }()
		return true
	case "am/dir", "am/backups", "am/restore":
		// Новый сервер без пользователей: восстановить бэкап можно только сидя за ним
		a.st.mu.RLock()
		setup := len(a.st.d.Users) == 0
		a.st.mu.RUnlock()
		if !setup || a.mgr == nil || a.id != "" || !local(r) || r.Method == "POST" && !isJSON(r) {
			return false
		}
		if low == "am/dir" {
			listDir(w, r)
		} else {
			a.mgr.backupAPI(w, r, low[3:])
		}
		return true
	case "am/setup":
		// Первого администратора можно создать только на самом сервере — не из интернета
		if r.Method != "POST" || !isJSON(r) || !local(r) {
			http.Error(w, "Первую настройку можно сделать только на самом сервере, по адресу http://localhost", 403)
			return true
		}
		var b struct{ Name, Pass string }
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b)
		b.Name = strings.TrimSpace(b.Name)
		if b.Name == "" || len([]rune(b.Pass)) < 6 {
			http.Error(w, "Нужен логин и пароль не короче 6 символов", 400)
			return true
		}
		h := hashPass(b.Pass)
		ok := false
		a.st.change(false, func(d *Data) {
			if len(d.Users) == 0 {
				id := newID()
				d.Users[id] = &User{ID: id, Name: b.Name, Pass: h, Admin: true}
				ok = true
			}
		})
		if !ok {
			http.Error(w, "Администратор уже создан", 409)
			return true
		}
		_ = a.st.save()
		w.WriteHeader(204)
		return true
	}
	return false
}

// listDir — выбор папки на сервере
func listDir(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	dirs := []M{}
	up := ""
	if p == "" {
		for _, x := range roots() {
			dirs = append(dirs, M{"name": x, "path": x})
		}
	} else {
		p = filepath.Clean(p)
		l, err := os.ReadDir(p)
		if err != nil {
			http.Error(w, "Папка не открывается: "+err.Error(), 400)
			return
		}
		for _, e := range l {
			n := e.Name()
			isDir := e.IsDir()
			if e.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				if fi, err := os.Stat(filepath.Join(p, n)); err == nil {
					isDir = fi.IsDir()
				}
			}
			if isDir && !strings.HasPrefix(n, ".") && !strings.HasPrefix(n, "$") {
				dirs = append(dirs, M{"name": n, "path": filepath.Join(p, n)})
			}
		}
		if x := filepath.Dir(p); x != p {
			up = x
		}
	}
	writeJSON(w, M{"path": p, "up": up, "dirs": dirs})
}

func (a *App) admin(w http.ResponseWriter, r *http.Request, s []string, q map[string]string, me *User) {
	op := ""
	if len(s) > 1 {
		op = s[1]
	}
	id := ""
	if len(s) > 2 {
		id = s[2]
	}
	switch op {
	case "news":
		if a.mgr == nil || a.id != "" {
			http.NotFound(w, r)
			return
		}
		id, _ := strconv.ParseInt(q["after"], 10, 64)
		writeJSON(w, a.mgr.newsAfter(id))
		return
	case "servers", "server", "multi", "autostart", "stop", "domain", "certificate":
		if a.mgr == nil || a.id != "" {
			http.NotFound(w, r)
			return
		}
		a.mgr.admin(w, r, s)
		return
	}
	if op == "source" {
		a.sourceAPI(w, r, id)
		return
	}
	if op == "catalog" && a.mgr != nil && a.mgr.cat != nil {
		a.mgr.cat.admin(a, w, r)
		return
	}
	if op == "backup" || op == "backupnow" || op == "backups" || op == "restore" {
		if a.mgr == nil || a.id != "" {
			http.NotFound(w, r)
			return
		}
		a.mgr.backupAPI(w, r, op)
		return
	}
	var b struct {
		ID, Name, Pass, Server                  string
		Paths                                   []string
		Admin, Disabled, Download               bool
		KeepMissingDays, ScanMinutes, Transcode int
		Scenes, Play, Quality, Party, Password  bool
		Edit, AllLibs                           bool
		Watch, Notify                           *bool
		Libs                                    []string
	}
	if r.Method == "POST" {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&b); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
	}
	bad := func(t string) { http.Error(w, t, 400) }
	done := func() { _ = a.st.save(); w.WriteHeader(204) }
	b.Name = strings.TrimSpace(b.Name)
	switch r.Method + " " + op {
	case "GET info":
		a.st.mu.RLock()
		d := &a.st.d
		miss, perr, noNfo := 0, 0, 0
		for _, m := range d.Movies {
			if m.missing() {
				miss++
			} else if m.ProbeErr != "" && m.ProbeSig != m.sig() {
				perr++
			}
			if m.Nfo == nil {
				noNfo++
			}
		}
		sd, st0 := a.sceneStats()
		out := M{"version": version, "config": M{"name": d.Config.ServerName, "keep": d.Config.KeepMissingDays, "scan": d.Config.ScanMinutes, "trans": d.Config.MaxTranscodes, "old": d.Config.OldServer, "scenes": !d.Config.NoScenes, "watch": !d.Config.NoWatch, "notify": !d.Config.NoNotify},
			"libraries": append([]Library{}, d.Config.Libraries...), "movies": len(d.Movies), "missing": miss, "broken": perr, "nonfo": noNfo, "scenes": []int{sd, st0}, "people": len(a.st.people), "pending": len(d.Pending)}
		a.st.mu.RUnlock()
		st := a.sc.status()
		sm := M{"running": st.Running, "phase": st.Phase, "found": st.Found, "done": st.Done, "total": st.Total, "warnings": st.Warnings}
		if !st.Last.IsZero() {
			sm["last"] = st.Last.Unix()
		}
		out["scan"], out["import"] = sm, a.imp.get()
		out["ffmpeg"] = tool("ffmpeg") != "" && tool("ffprobe") != ""
		play := []string{}
		for _, x := range a.hls.list() {
			x.mu.Lock()
			if time.Since(x.last) < time.Minute {
				play = append(play, x.title)
			}
			x.mu.Unlock()
		}
		out["playing"] = play
		writeJSON(w, out)
	case "GET dir":
		listDir(w, r)
	case "POST library":
		var paths []string
		for _, p := range b.Paths {
			if p = strings.TrimSpace(p); p != "" {
				if !filepath.IsAbs(p) {
					bad("Нужен полный путь к папке, например M:\\Фильмы")
					return
				}
				paths = append(paths, filepath.Clean(p))
			}
		}
		if b.Name == "" || len(paths) == 0 {
			bad("Нужны название раздела и хотя бы одна папка")
			return
		}
		a.st.change(false, func(d *Data) {
			for i := range d.Config.Libraries {
				if d.Config.Libraries[i].ID == b.ID {
					l := append([]Library{}, d.Config.Libraries...)
					l[i].Name, l[i].Paths = b.Name, paths
					d.Config.Libraries = l
					return
				}
			}
			d.Config.Libraries = append(append([]Library{}, d.Config.Libraries...), Library{newID(), b.Name, paths})
		})
		a.sc.start(false)
		done()
	case "DELETE library":
		a.st.change(true, func(d *Data) {
			var l []Library
			for _, x := range d.Config.Libraries {
				if x.ID != id {
					l = append(l, x)
				}
			}
			d.Config.Libraries = l
			for k, m := range d.Movies {
				if m.LibID == id {
					stash(d, m)
					delete(d.Movies, k)
				}
			}
		})
		done()
	case "POST scan":
		a.sc.start(true)
		done()
	case "POST settings":
		if b.KeepMissingDays < 0 || b.ScanMinutes < 0 || b.Transcode < 0 || b.Transcode > 8 {
			bad("Проверьте значения")
			return
		}
		a.st.change(false, func(d *Data) {
			c := &d.Config
			c.NoScenes = !b.Scenes
			if b.Watch != nil {
				c.NoWatch = !*b.Watch
			}
			if b.Notify != nil {
				c.NoNotify = !*b.Notify
			}
			c.KeepMissingDays, c.ScanMinutes, c.MaxTranscodes, c.OldServer = b.KeepMissingDays, b.ScanMinutes, b.Transcode, strings.TrimSpace(b.Server)
		})
		done()
	case "GET movies":
		a.st.mu.RLock()
		type mv struct {
			k string
			v M
		}
		var l []mv
		for _, m := range a.st.d.Movies {
			mt := m.meta()
			x := M{"id": m.ID, "name": mt.Title, "year": mt.Year, "path": m.Path, "nfo": m.Nfo != nil, "missing": m.missing(), "error": ""}
			if m.missing() {
				x["since"] = m.MissingSince.Unix()
			} else if m.ProbeSig != m.sig() {
				x["error"] = m.ProbeErr
				x["wait"] = m.ProbeErr == ""
			}
			if i, ok := m.image("Primary"); ok {
				x["poster"] = i.Sig
			}
			l = append(l, mv{sortTitle(&mt), x})
		}
		a.st.mu.RUnlock()
		sort.Slice(l, func(i, j int) bool { return naturalCmp(l[i].k, l[j].k) < 0 })
		out := []M{}
		for _, x := range l {
			out = append(out, x.v)
		}
		writeJSON(w, out)
	case "POST reread": // забыть NFO, сведения о файле и правку и прочитать заново
		a.st.change(false, func(d *Data) {
			if m := d.Movies[id]; m != nil {
				m.NfoSig, m.ProbeSig, m.ActorsSig, m.ScenesSig, m.Edit, m.Lock = "", "", "", "", nil, false
				_ = os.RemoveAll(filepath.Join(a.st.dir, "scenes", id))
			}
		})
		a.sc.start(false)
		done()
	case "DELETE movie":
		if m, ok := a.snap(id); ok && m.Link != nil { // видео по ссылке; без каталога — со всеми сериями
			for _, x := range a.group(&m) {
				a.dropLink(x)
			}
		}
		a.st.change(true, func(d *Data) {
			if m := d.Movies[id]; m != nil && m.Link == nil {
				logf("Убран из списка вручную: %s", m.Path)
				stash(d, m)
				delete(d.Movies, id)
			}
		})
		done()
	case "GET users":
		a.st.mu.RLock()
		out := []M{}
		for _, u := range a.st.d.Users {
			out = append(out, M{"id": u.ID, "name": u.Name, "admin": u.Admin, "disabled": u.Disabled, "download": !u.NoLoad, "play": !u.NoPlay, "quality": !u.NoTrans, "party": !u.NoParty, "password": !u.NoPass, "edit": u.Edit, "libs": u.Libs, "legacy": u.Legacy, "me": u.ID == me.ID})
		}
		a.st.mu.RUnlock()
		sort.Slice(out, func(i, j int) bool { return norm(out[i]["name"].(string)) < norm(out[j]["name"].(string)) })
		writeJSON(w, out)
	case "POST user":
		if b.Pass != "" && len([]rune(b.Pass)) < 6 {
			bad("Пароль не короче 6 символов")
			return
		}
		if b.Name == "" || b.ID == "" && b.Pass == "" {
			bad("Нужны логин и пароль")
			return
		}
		h := ""
		if b.Pass != "" {
			h = hashPass(b.Pass)
		}
		msg := ""
		a.st.change(false, func(d *Data) {
			for _, x := range d.Users {
				if norm(x.Name) == norm(b.Name) && x.ID != b.ID {
					msg = "Такой логин уже есть"
					return
				}
			}
			u := d.Users[b.ID]
			if u == nil {
				if b.ID != "" {
					msg = "Пользователь не найден"
					return
				}
				u = &User{ID: newID()}
				d.Users[u.ID] = u
			}
			if u.ID == me.ID && (!b.Admin || b.Disabled) {
				msg = "Нельзя отключить самого себя"
				return
			}
			u.Name, u.Admin, u.Disabled, u.NoLoad = b.Name, b.Admin, b.Disabled, !b.Download
			u.NoPlay, u.NoTrans, u.NoParty, u.NoPass, u.Edit = !b.Play, !b.Quality, !b.Party, !b.Password, b.Edit
			u.Libs = nil
			if !b.AllLibs {
				u.Libs = append([]string{}, b.Libs...)
			}
			if h != "" {
				u.Pass, u.Legacy = h, false
				for k, t := range d.Tokens { // новый пароль — старые входы закрыты
					if t.UserID == u.ID && u.ID != me.ID {
						delete(d.Tokens, k)
					}
				}
			}
		})
		if msg != "" {
			bad(msg)
			return
		}
		done()
	case "DELETE user":
		if id == me.ID {
			bad("Нельзя удалить самого себя")
			return
		}
		a.st.change(false, func(d *Data) {
			delete(d.Users, id)
			delete(d.UD, id)
			for k, t := range d.Tokens {
				if t.UserID == id {
					delete(d.Tokens, k)
				}
			}
		})
		done()
	case "POST import":
		if err := a.startImport(b.Server, b.Name, b.Pass); err != nil {
			bad(err.Error())
			return
		}
		done()
	case "GET log":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, logTail())
	default:
		http.NotFound(w, r)
	}
}
