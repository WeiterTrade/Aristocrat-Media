package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Бэкап: база (биографии, правки, пользователи, история, настройки) и картинки, загруженные в
// программу. Видео и всё, что лежит рядом с ним, не копируется. Один файл в день: база целиком,
// картинки — только новые и изменённые. Про остальные в файле записано, в каком прежнем бэкапе они лежат.

const (
	backupPrefix = "AristocratMedia-"
	backupKeep   = 30
	staging      = "restore"
	stagingOK    = "restore.ready"
)

type BackupConf struct {
	Dir  string
	Hour int
}

type backFile struct {
	Size int64
	Sig  string // размер и время изменения
	Pack string // в каком бэкапе лежит
}

type backManifest struct {
	App     string
	Version int
	Created time.Time
	Dir     string // папка данных на прежнем компьютере
	Movies  int
	People  int
	Users   int
	Files   map[string]backFile
}

type backPack struct {
	Name    string
	Size    int64
	Created time.Time
	Needs   []string
}

// backState — что уже сохранено; лежит рядом с базой
type backState struct {
	Dir   string
	Hash  string // отпечаток последней базы
	Last  time.Time
	Files map[string]backFile
	Packs []backPack
}

type backups struct {
	run  sync.Mutex
	mu   sync.Mutex
	busy string
	err  string
	fail time.Time
}

var (
	rxBackName = regexp.MustCompile(`^AristocratMedia-\d{8}-\d{6}\.zip$`)
	rxBackFile = regexp.MustCompile(`^(servers\.json|(servers/[0-9a-f]{1,32}/)?(db\.json|(images|people)/[^/\\:]+))$`)
)

func (b *backups) set(busy, err string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.busy, b.err = busy, err
	if err != "" {
		b.fail = time.Now()
	}
}

func (m *Manager) backState() backState {
	var s backState
	if b, err := os.ReadFile(filepath.Join(m.dir, "backup.json")); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

func (m *Manager) backupConf() BackupConf {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.Backup == nil {
		return BackupConf{Hour: 4}
	}
	return *m.cfg.Backup
}

func (m *Manager) backupInfo() M {
	c, s := m.backupConf(), m.backState()
	m.bk.mu.Lock()
	defer m.bk.mu.Unlock()
	o := M{"dir": c.Dir, "hour": c.Hour, "busy": m.bk.busy, "error": m.bk.err, "count": 0}
	if c.Dir != "" && s.Dir == c.Dir && !s.Last.IsZero() {
		o["last"], o["count"] = s.Last.Unix(), len(s.Packs)
		if len(s.Packs) > 0 {
			o["size"] = s.Packs[len(s.Packs)-1].Size
		}
	}
	return o
}

func (m *Manager) setBackup(dir string, hour int) error {
	if dir = strings.TrimSpace(dir); dir != "" {
		if !filepath.IsAbs(dir) {
			return errors.New("нужен полный путь к папке, например X:\\Бэкапы")
		}
		dir = filepath.Clean(dir)
		if pathKey(dir) == pathKey(m.dir) || strings.HasPrefix(pathKey(dir), pathKey(m.dir)+string(filepath.Separator)) {
			return errors.New("это папка самой программы: если диск сломается, пропадёт и бэкап. Выберите другую")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("папка недоступна: %v", err)
		}
	}
	if hour < 0 || hour > 23 {
		return errors.New("час должен быть от 0 до 23")
	}
	m.mu.Lock()
	m.cfg.Backup = &BackupConf{Dir: dir, Hour: hour}
	err := m.save()
	m.mu.Unlock()
	if dir == "" {
		m.bk.set("", "")
	}
	return err
}

// backupDue: пришёл ли час. Если сервер в это время был выключен — при первой возможности
func backupDue(now, last time.Time, hour int) bool {
	at := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
	if now.Before(at) {
		at = at.AddDate(0, 0, -1)
	}
	return last.Before(at)
}

func (m *Manager) backupLoop() {
	m.main.every(time.Minute, func() {
		c := m.backupConf()
		if c.Dir == "" {
			return
		}
		m.bk.mu.Lock()
		wait := m.bk.busy != "" || time.Since(m.bk.fail) < time.Hour
		m.bk.mu.Unlock()
		s := m.backState()
		if s.Dir != c.Dir {
			s.Last = time.Time{}
		}
		if !wait && backupDue(time.Now(), s.Last, c.Hour) {
			_ = m.backup()
		}
	})
}

// source — откуда брать данные одного сервера: работающего или выключенного
type backSource struct {
	rel string // "" или servers/<id>/
	dir string
	app *App
}

func (m *Manager) backSources() []backSource {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := []backSource{{"", m.dir, m.main}}
	for _, c := range m.cfg.Servers {
		if d := m.extDir(c.ID); m.ext[c.ID] != nil || exists(filepath.Join(d, "db.json")) {
			l = append(l, backSource{"servers/" + c.ID + "/", d, m.ext[c.ID]})
		}
	}
	return l
}

func (s backSource) db() ([]byte, error) {
	if s.app == nil {
		return os.ReadFile(filepath.Join(s.dir, "db.json"))
	}
	s.app.st.mu.RLock()
	defer s.app.st.mu.RUnlock()
	return json.Marshal(&s.app.st.d)
}

func (m *Manager) backup() (err error) {
	if !m.bk.run.TryLock() {
		return errors.New("бэкап уже делается")
	}
	defer m.bk.run.Unlock()
	m.bk.set("Собираю данные", "")
	defer func() {
		if err != nil {
			logf("Бэкап не сделан: %v", err)
			m.bk.set("", err.Error())
		} else {
			m.bk.set("", "")
		}
	}()
	c := m.backupConf()
	if c.Dir == "" {
		return errors.New("не выбрана папка для бэкапов")
	}
	ents, err := retryRead(func() ([]os.DirEntry, error) { return os.ReadDir(c.Dir) })
	if err != nil {
		return fmt.Errorf("папка для бэкапов недоступна: %v", err)
	}
	have := map[string]int64{}
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && rxBackName.MatchString(e.Name()) {
			have[e.Name()] = fi.Size()
		}
	}
	st := m.backState()
	if st.Dir != c.Dir {
		st = backState{Dir: c.Dir}
	}
	// Прежний бэкап пропал или повреждён — всё, что в нём было, сохраним заново
	good := map[string]bool{}
	var packs []backPack
	for _, p := range st.Packs {
		if n, ok := have[p.Name]; ok && n == p.Size {
			good[p.Name] = true
			packs = append(packs, p)
		}
	}

	now := time.Now()
	name := backupPrefix + now.Format("20060102-150405") + ".zip"
	for _, ok := have[name]; ok; _, ok = have[name] {
		now = now.Add(time.Second)
		name = backupPrefix + now.Format("20060102-150405") + ".zip"
	}
	man := backManifest{App: "AristocratMedia", Version: 1, Created: now, Dir: m.dir, Files: map[string]backFile{}}
	type blob struct {
		rel string
		b   []byte
	}
	var dbs []blob
	type src struct{ rel, path string }
	var add []src
	sum := sha256.New()
	for _, s := range m.backSources() {
		b, err := s.db() // сначала база, потом картинки: всё, на что она ссылается, уже на диске
		if err != nil {
			return fmt.Errorf("база не читается: %v", err)
		}
		var d struct {
			Movies, People, Users map[string]json.RawMessage
		}
		if err := json.Unmarshal(b, &d); err != nil {
			return fmt.Errorf("база не читается: %v", err)
		}
		man.Movies += len(d.Movies)
		man.Users += len(d.Users)
		man.People += len(d.People)
		dbs = append(dbs, blob{s.rel + "db.json", b})
		sum.Write(b)
		for _, sub := range []string{"images", "people"} {
			l, err := os.ReadDir(filepath.Join(s.dir, sub))
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			for _, e := range l {
				fi, err := e.Info()
				if err != nil || !fi.Mode().IsRegular() || strings.HasSuffix(e.Name(), ".tmp") {
					continue
				}
				rel := s.rel + sub + "/" + e.Name()
				if !rxBackFile.MatchString(rel) {
					continue
				}
				f := backFile{Size: fi.Size(), Sig: fmt.Sprintf("%d-%d", fi.Size(), fi.ModTime().UnixNano())}
				if o, ok := st.Files[rel]; ok && o.Sig == f.Sig && good[o.Pack] {
					f.Pack = o.Pack
				} else {
					f.Pack = name
					add = append(add, src{rel, filepath.Join(s.dir, sub, e.Name())})
				}
				man.Files[rel] = f
			}
		}
	}
	m.mu.Lock()
	cfg, err := json.MarshalIndent(m.cfg, "", "  ")
	m.mu.Unlock()
	if err != nil {
		return err
	}
	dbs = append(dbs, blob{"servers.json", cfg})
	sum.Write(cfg)
	hash := hex.EncodeToString(sum.Sum(nil))
	save := func() error {
		st.Last, st.Packs = now, packs
		b, err := json.Marshal(st)
		if err != nil {
			return err
		}
		t := filepath.Join(m.dir, "backup.json")
		if err := os.WriteFile(t+".tmp", b, 0o600); err != nil {
			return err
		}
		return os.Rename(t+".tmp", t)
	}
	if n := len(packs); len(add) == 0 && st.Hash == hash && n > 0 && len(man.Files) == len(st.Files) && packs[n-1].Name == st.Packs[len(st.Packs)-1].Name {
		logf("Бэкап: с прошлого раза ничего не изменилось")
		return save()
	}

	m.bk.set("Упаковываю", "")
	tmp := filepath.Join(m.dir, "backup.tmp")
	defer os.Remove(tmp)
	size, err := func() (int64, error) {
		f, err := os.Create(tmp)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		z := zip.NewWriter(f)
		put := func(rel string, method uint16, r io.Reader) (int64, error) {
			w, err := z.CreateHeader(&zip.FileHeader{Name: rel, Method: method, Modified: now})
			if err != nil {
				return 0, err
			}
			return io.Copy(w, r)
		}
		for _, x := range add {
			r, err := os.Open(x.path)
			if os.IsNotExist(err) {
				delete(man.Files, x.rel) // картинку убрали, пока шёл бэкап
				continue
			} else if err != nil {
				return 0, err
			}
			n, err := put(x.rel, zip.Store, r)
			r.Close()
			if err != nil {
				return 0, err
			}
			v := man.Files[x.rel]
			if v.Size != n {
				v.Size, v.Sig = n, "" // менялась на ходу: в следующий раз сохраним ещё раз
				man.Files[x.rel] = v
			}
		}
		for _, d := range dbs {
			if _, err := put(d.rel, zip.Deflate, strings.NewReader(string(d.b))); err != nil {
				return 0, err
			}
		}
		b, err := json.Marshal(man)
		if err != nil {
			return 0, err
		}
		if _, err := put("manifest.json", zip.Deflate, strings.NewReader(string(b))); err != nil {
			return 0, err
		}
		if err := z.Close(); err != nil {
			return 0, err
		}
		fi, err := f.Stat()
		if err != nil {
			return 0, err
		}
		return fi.Size(), nil
	}()
	if err != nil {
		return err
	}

	m.bk.set("Копирую в папку бэкапов", "")
	to := filepath.Join(c.Dir, name)
	if err := copyFile(tmp, to+".part", size); err != nil {
		_ = os.Remove(to + ".part")
		return fmt.Errorf("не удалось записать в папку бэкапов: %v", err)
	}
	if err := os.Rename(to+".part", to); err != nil {
		_ = os.Remove(to + ".part")
		return fmt.Errorf("не удалось записать в папку бэкапов: %v", err)
	}
	needs := map[string]bool{}
	for _, f := range man.Files {
		if f.Pack != name {
			needs[f.Pack] = true
		}
	}
	p := backPack{Name: name, Size: size, Created: now}
	for n := range needs {
		p.Needs = append(p.Needs, n)
	}
	sort.Strings(p.Needs)
	packs = append(packs, p)
	st.Files, st.Hash = man.Files, hash
	packs = prune(packs, func(n string) bool {
		err := os.Remove(filepath.Join(c.Dir, n))
		return err == nil || os.IsNotExist(err)
	})
	logf("Бэкап готов: %s, %.1f МБ, новых картинок %d", name, float64(size)/(1<<20), len(add))
	return save()
}

// prune оставляет последние backupKeep бэкапов и все более старые, без которых их не восстановить
func prune(l []backPack, del func(string) bool) []backPack {
	if len(l) <= backupKeep {
		return l
	}
	need := map[string]bool{}
	for _, p := range l[len(l)-backupKeep:] {
		need[p.Name] = true
		for _, n := range p.Needs {
			need[n] = true
		}
	}
	var out []backPack
	for _, p := range l {
		if need[p.Name] || !del(p.Name) {
			out = append(out, p)
		}
	}
	return out
}

func copyFile(from, to string, size int64) error {
	r, err := os.Open(from)
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := os.Create(to)
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(struct{ io.Writer }{w}, struct{ io.Reader }{r}, make([]byte, 1<<20))
	if e := w.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if fi, err := os.Stat(to); err != nil {
		return err
	} else if fi.Size() != size {
		return errors.New("файл записался не полностью")
	}
	return nil
}

// ---------- Восстановление ----------

func readZip(z *zip.Reader, name string, max int64) ([]byte, error) {
	for _, f := range z.File {
		if f.Name == name {
			r, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer r.Close()
			b, err := io.ReadAll(io.LimitReader(r, max+1))
			if err == nil && int64(len(b)) > max {
				err = errors.New("файл слишком большой")
			}
			return b, err
		}
	}
	return nil, os.ErrNotExist
}

func readManifest(z *zip.Reader) (*backManifest, error) {
	b, err := readZip(z, "manifest.json", 256<<20)
	if err != nil {
		return nil, err
	}
	var m backManifest
	if err := json.Unmarshal(b, &m); err != nil || m.App != "AristocratMedia" {
		return nil, errors.New("это не бэкап Aristocrat Media")
	}
	if m.Version > 1 {
		return nil, errors.New("бэкап сделан более новой версией программы, сначала обновите её")
	}
	return &m, nil
}

func listBackups(dir string) ([]M, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("папка не открывается: %v", err)
	}
	have := map[string]bool{}
	var names []string
	for _, e := range ents {
		if rxBackName.MatchString(e.Name()) {
			have[e.Name()] = true
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	if len(names) > backupKeep {
		names = names[:backupKeep]
	}
	out := []M{}
	for _, n := range names {
		z, err := zip.OpenReader(filepath.Join(dir, n))
		if err != nil {
			out = append(out, M{"name": n, "error": "файл повреждён или ещё не докачан"})
			continue
		}
		man, err := readManifest(&z.Reader)
		z.Close()
		if err != nil {
			out = append(out, M{"name": n, "error": err.Error()})
			continue
		}
		lost := 0
		for _, f := range man.Files {
			if !have[f.Pack] {
				lost++
			}
		}
		out = append(out, M{"name": n, "date": man.Created.Unix(), "movies": man.Movies, "people": man.People, "users": man.Users, "lost": lost})
	}
	return out, nil
}

// rebase переводит пути к картинкам из папки данных старого компьютера в новую
func (d *Data) rebase(from, to string) {
	f := strings.TrimRight(strings.ReplaceAll(from, "\\", "/"), "/") + "/"
	fix := func(i *Img) {
		if i == nil {
			return
		}
		if p := strings.ReplaceAll(i.Path, "\\", "/"); len(p) > len(f) && strings.EqualFold(p[:len(f)], f) {
			i.Path = filepath.Join(to, filepath.FromSlash(p[len(f):]))
		}
	}
	all := func(m map[string]Img) {
		for k, v := range m {
			fix(&v)
			m[k] = v
		}
	}
	for k, v := range d.Posters {
		fix(&v)
		d.Posters[k] = v
	}
	for _, m := range d.Movies {
		all(m.Uploaded)
		all(m.Fallback)
	}
	for _, p := range d.Pending {
		all(p.Images)
		all(p.Uploaded)
	}
	for _, p := range d.People {
		fix(p.Image)
	}
	for _, u := range d.Users {
		fix(u.Avatar)
	}
}

// prepare распаковывает бэкап рядом с работающей базой. Сама замена — при следующем запуске (finishRestore)
func (m *Manager) prepare(dir, name string) (lost int, err error) {
	if !rxBackName.MatchString(name) {
		return 0, errors.New("бэкап не найден")
	}
	if !m.bk.run.TryLock() {
		return 0, errors.New("сейчас делается бэкап, попробуйте через минуту")
	}
	defer m.bk.run.Unlock()
	st := filepath.Join(m.dir, staging)
	_ = os.Remove(filepath.Join(m.dir, stagingOK))
	if err := os.RemoveAll(st); err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(st)
		}
	}()
	z, err := zip.OpenReader(filepath.Join(dir, name))
	if err != nil {
		return 0, errors.New("файл бэкапа повреждён или ещё не докачан")
	}
	defer z.Close()
	man, err := readManifest(&z.Reader)
	if err != nil {
		return 0, err
	}
	write := func(rel string, r io.Reader) error {
		p := filepath.Join(st, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		w, err := os.Create(p)
		if err != nil {
			return err
		}
		_, err = io.Copy(w, r)
		if e := w.Close(); err == nil {
			err = e
		}
		return err
	}
	main := false
	for _, f := range z.File {
		if !rxBackFile.MatchString(f.Name) || strings.Contains(f.Name, "images/") || strings.Contains(f.Name, "people/") {
			continue
		}
		b, err := readZip(&z.Reader, f.Name, 2<<30)
		if err != nil {
			return 0, fmt.Errorf("база в бэкапе не читается: %v", err)
		}
		if f.Name == "servers.json" {
			var c ManagerConf
			if err := json.Unmarshal(b, &c); err != nil {
				return 0, errors.New("настройки в бэкапе не читаются")
			}
		} else {
			var d Data
			if err := json.Unmarshal(b, &d); err != nil {
				return 0, errors.New("база в бэкапе не читается")
			}
			main = main || f.Name == "db.json"
			d.rebase(man.Dir, m.dir)
			if b, err = json.Marshal(&d); err != nil {
				return 0, err
			}
		}
		if err := write(f.Name, strings.NewReader(string(b))); err != nil {
			return 0, err
		}
	}
	if !main {
		return 0, errors.New("в бэкапе нет базы")
	}
	byPack := map[string]map[string]backFile{}
	for rel, f := range man.Files {
		if !rxBackFile.MatchString(rel) || !rxBackName.MatchString(f.Pack) {
			return 0, errors.New("бэкап повреждён")
		}
		if byPack[f.Pack] == nil {
			byPack[f.Pack] = map[string]backFile{}
		}
		byPack[f.Pack][rel] = f
	}
	for pack, want := range byPack {
		func() {
			x, err := zip.OpenReader(filepath.Join(dir, pack))
			if err != nil {
				return
			}
			defer x.Close()
			for _, f := range x.File {
				if _, ok := want[f.Name]; !ok {
					continue
				}
				r, e := f.Open()
				if e == nil {
					e = write(f.Name, r)
					r.Close()
				}
				if e == nil {
					delete(want, f.Name)
				} else {
					logf("Из бэкапа не прочитана картинка %s: %v", f.Name, e)
					_ = os.Remove(filepath.Join(st, filepath.FromSlash(f.Name)))
				}
			}
		}()
		lost += len(want)
	}
	if err := os.WriteFile(filepath.Join(m.dir, stagingOK), []byte(name), 0o644); err != nil {
		return 0, err
	}
	logf("Бэкап %s распакован, картинок не нашлось: %d", name, lost)
	return lost, nil
}

// finishRestore — при запуске, до открытия базы. Прежние данные не удаляются, а откладываются в папку
func finishRestore(dir string) error {
	ok, st := filepath.Join(dir, stagingOK), filepath.Join(dir, staging)
	if !exists(ok) {
		return nil
	}
	if b, _ := os.ReadFile(ok); string(b) != "moved" {
		old := filepath.Join(dir, "before-restore-"+time.Now().Format("20060102-150405"))
		if err := os.MkdirAll(old, 0o755); err != nil {
			return err
		}
		for _, n := range []string{"servers.json", "images", "people", "servers", "index", "scenes", "backup.json", "db.json.bak", "db.json"} {
			if p := filepath.Join(dir, n); exists(p) {
				if err := retryMove(p, filepath.Join(old, n)); err != nil {
					return fmt.Errorf("не удалось восстановить бэкап: %v", err)
				}
			}
		}
		if err := os.WriteFile(ok, []byte("moved"), 0o644); err != nil {
			return err
		}
	}
	// База — последней: если прервётся, при следующем запуске продолжим с этого места
	for _, n := range []string{"servers.json", "images", "people", "servers", "db.json"} {
		if p := filepath.Join(st, n); exists(p) {
			if err := retryMove(p, filepath.Join(dir, n)); err != nil {
				return fmt.Errorf("не удалось восстановить бэкап: %v", err)
			}
		}
	}
	_ = os.Remove(ok)
	_ = os.RemoveAll(st)
	logf("Данные восстановлены из бэкапа")
	return nil
}

// retryMove: в Windows антивирус может ненадолго занять файл
func retryMove(a, b string) (err error) {
	for i := 0; i < 20; i++ {
		if err = os.Rename(a, b); err == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return err
}

// backupAPI — /am/backup…; открыт администратору, а до первой настройки — на самом сервере
func (m *Manager) backupAPI(w http.ResponseWriter, r *http.Request, op string) {
	var b struct {
		Dir, Name string
		Hour      int
	}
	if r.Method == "POST" {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
	}
	var err error
	switch r.Method + " " + op {
	case "GET backup":
		writeJSON(w, m.backupInfo())
		return
	case "POST backup":
		err = m.setBackup(b.Dir, b.Hour)
	case "POST backupnow":
		if m.backupConf().Dir == "" {
			err = errors.New("сначала выберите папку")
		} else {
			go func() { _ = m.backup() }()
		}
	case "GET backups":
		var l []M
		if l, err = listBackups(r.URL.Query().Get("path")); err == nil {
			writeJSON(w, l)
			return
		}
	case "POST restore":
		var lost int
		if lost, err = m.prepare(b.Dir, b.Name); err == nil {
			writeJSON(w, M{"lost": lost})
			go func() { time.Sleep(500 * time.Millisecond); m.restart() }()
			return
		}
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
