package main

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var videoExt = map[string]bool{".mkv": true, ".mp4": true, ".m4v": true, ".avi": true, ".mov": true, ".wmv": true, ".ts": true,
	".m2ts": true, ".webm": true, ".mpg": true, ".mpeg": true, ".flv": true}
var picExt = []string{".jpg", ".jpeg", ".png", ".webp"}
var skipDirs = map[string]bool{"trailers": true, "trailer": true, "extras": true, "sample": true, "samples": true, "@eadir": true,
	"$recycle.bin": true, "system volume information": true, "lost+found": true, "behind the scenes": true, "extrafanart": true, "featurettes": true}

type ScanStatus struct {
	Running  bool
	Phase    string
	Found    int
	Done     int
	Total    int
	Last     time.Time
	Warnings []string
}

type Scanner struct {
	a       *App
	mu      sync.Mutex
	st      ScanStatus
	again   bool
	force   bool
	offline map[string]bool // недоступные папки

	evFirst, evLast time.Time // изменения, о которых сообщила система
	later           time.Time // когда вернуться к файлу, который ещё копируется
	nextPoll        time.Time
	polling         bool
	print           uint64 // отпечаток списка файлов при последнем сканировании
	added, fixed    []string
	ran             bool
}

func (s *Scanner) status() ScanStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	st.Warnings = append([]string{}, st.Warnings...)
	return st
}

func (s *Scanner) set(f func(*ScanStatus)) { s.mu.Lock(); f(&s.st); s.mu.Unlock() }

// start запускает сканирование; если оно уже идёт — повторит после окончания
func (s *Scanner) start(force bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if force {
		s.force = true
	}
	if s.st.Running {
		s.again = true
		return
	}
	s.st = ScanStatus{Running: true, Phase: "Ищу файлы", Last: s.st.Last}
	go func() {
		for {
			s.mu.Lock()
			f := s.force
			s.force, s.again = false, false
			s.mu.Unlock()
			s.run(f)
			s.mu.Lock()
			if !s.again || s.a.stopped() {
				s.st.Running = false
				s.st.Phase = ""
				s.st.Last = time.Now()
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
		}
	}()
}

// loop — автоматическое сканирование и ожидание отключённого диска
func (s *Scanner) loop() {
	select {
	case <-s.a.quit:
		return
	case <-time.After(3 * time.Second):
	}
	s.start(false)
	go s.watchLoop()
	s.a.every(time.Minute, s.tick)
}

func (s *Scanner) tick() {
	st := s.status()
	if st.Running {
		return
	}
	s.a.st.mu.RLock()
	every := s.a.st.d.Config.ScanMinutes
	s.a.st.mu.RUnlock()
	if every > 0 && time.Since(st.Last) > time.Duration(every)*time.Minute {
		s.start(false)
		return
	}
	s.mu.Lock()
	var off []string
	for p := range s.offline {
		off = append(off, p)
	}
	s.mu.Unlock()
	for _, p := range off {
		if l, err := os.ReadDir(p); err == nil && len(l) > 0 {
			logf("Папка снова доступна: %s", p)
			s.start(false)
			return
		}
	}
}

func retryRead[T any](f func() (T, error)) (T, error) {
	var v T
	var err error
	for i, d := range []time.Duration{0, time.Second, 4 * time.Second} {
		_ = i
		time.Sleep(d)
		if v, err = f(); err == nil || errors.Is(err, os.ErrNotExist) {
			return v, err
		}
	}
	return v, err
}

type dirFiles struct {
	path  string
	files []string // имена
	low   map[string]string
	info  map[string]os.DirEntry
	sub   map[string]string
	vids  int
}

type foundFile struct {
	dir  *dirFiles
	name string
	size int64
	mt   int64
	lib  string
	root string
}

func (s *Scanner) walk(dir string, depth int, failed map[string]bool, visit func(*dirFiles)) {
	s.walkDir(dir, depth, failed, visit, false)
}

func (s *Scanner) walkQuiet(dir string, depth int, failed map[string]bool, visit func(*dirFiles)) {
	s.walkDir(dir, depth, failed, visit, true)
}

func (s *Scanner) walkDir(dir string, depth int, failed map[string]bool, visit func(*dirFiles), silent bool) {
	if s.a.stopped() {
		return
	}
	var ents []os.DirEntry
	var err error
	if silent {
		ents, err = os.ReadDir(dir)
	} else {
		ents, err = retryRead(func() ([]os.DirEntry, error) { return os.ReadDir(dir) })
	}
	if err != nil {
		failed[pathKey(dir)] = true
		if !silent {
			s.warn(fmt.Sprintf("Папка не читается: %s (%v)", dir, err))
		}
		return
	}
	d := &dirFiles{path: dir, low: map[string]string{}, info: map[string]os.DirEntry{}, sub: map[string]string{}}
	var subs []string
	for _, e := range ents {
		n := e.Name()
		l := strings.ToLower(n)
		isDir := e.IsDir()
		if e.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			if fi, err := os.Stat(filepath.Join(dir, n)); err == nil {
				isDir = fi.IsDir()
			}
		}
		if isDir {
			d.sub[l] = n
			if !strings.HasPrefix(n, ".") && !skipDirs[l] {
				subs = append(subs, n)
			}
			continue
		}
		d.files = append(d.files, n)
		d.low[l] = n
		d.info[n] = e
		if isVideo(l) {
			d.vids++
		}
	}
	visit(d)
	if depth < 12 {
		for _, n := range subs {
			s.walkDir(filepath.Join(dir, n), depth+1, failed, visit, silent)
		}
	}
}

func isVideo(low string) bool {
	if !videoExt[filepath.Ext(low)] || strings.HasPrefix(low, ".") {
		return false
	}
	b := strings.TrimSuffix(low, filepath.Ext(low))
	return b != "sample" && b != "trailer" && !strings.HasSuffix(b, "-trailer") && !strings.HasSuffix(b, "-sample") && !strings.HasSuffix(b, ".sample")
}

func (s *Scanner) warn(t string) {
	logf("%s", t)
	s.set(func(st *ScanStatus) {
		if len(st.Warnings) < 50 {
			st.Warnings = append(st.Warnings, t)
		}
	})
}

func (d *dirFiles) sigOf(name string) (string, int64, int64, error) {
	fi, err := retryRead(func() (os.FileInfo, error) { return os.Stat(filepath.Join(d.path, name)) })
	if err != nil {
		return "", 0, 0, err
	}
	return fmt.Sprintf("%d-%d", fi.Size(), fi.ModTime().Unix()), fi.Size(), fi.ModTime().Unix(), nil
}

func (d *dirFiles) entSig(name string) (string, int64, int64, error) {
	if e := d.info[name]; e != nil && e.Type().IsRegular() {
		if fi, err := e.Info(); err == nil {
			return fmt.Sprintf("%d-%d", fi.Size(), fi.ModTime().Unix()), fi.Size(), fi.ModTime().Unix(), nil
		}
	}
	return d.sigOf(name)
}

func (s *Scanner) run(force bool) {
	st := s.a.st
	st.mu.RLock()
	libs := append([]Library{}, st.d.Config.Libraries...)
	st.mu.RUnlock()
	s.set(func(x *ScanStatus) { x.Phase, x.Found, x.Done, x.Total, x.Warnings = "Ищу файлы", 0, 0, 0, nil })
	offline := map[string]bool{}
	seen := map[string]bool{}
	failed := map[string]bool{}
	okRoots := map[string]bool{}
	var found []foundFile
	old := map[string]bool{}
	st.mu.RLock()
	for _, m := range st.d.Movies {
		old[pathKey(m.Path)] = true
	}
	st.mu.RUnlock()
	print := fnv.New64a()
	s.added, s.fixed = nil, nil
	for _, lib := range libs {
		for _, root := range lib.Paths {
			root := filepath.Clean(root)
			n := 0
			before := failed[pathKey(root)]
			s.walk(root, 0, failed, func(d *dirFiles) {
				n += len(d.files) + len(d.sub)
				d.print(print)
				for _, f := range d.files {
					if !isVideo(strings.ToLower(f)) {
						continue
					}
					k := pathKey(filepath.Join(d.path, f))
					if seen[k] {
						continue
					}
					_, size, mt, err := d.entSig(f)
					if err != nil {
						failed[k] = true
						continue
					}
					if size == 0 {
						continue
					}
					if !old[k] && time.Since(time.Unix(mt, 0)) < time.Hour && (fresh(filepath.Join(d.path, f)) || writing(filepath.Join(d.path, f))) {
						seen[k] = true // ещё копируется: вернёмся к нему чуть позже
						s.mu.Lock()
						s.later = time.Now().Add(10 * time.Second)
						s.mu.Unlock()
						continue
					}
					seen[k] = true
					found = append(found, foundFile{d, f, size, mt, lib.ID, root})
					s.set(func(x *ScanStatus) { x.Found++ })
				}
			})
			// Пустой корень — это отключённый диск, а не «все фильмы удалены»
			if (failed[pathKey(root)] && !before) || n == 0 {
				offline[root] = true
				if n == 0 && !failed[pathKey(root)] {
					s.warn("Папка пустая или диск не подключён: " + root)
				}
			} else {
				okRoots[pathKey(root)] = true
			}
		}
	}
	s.mu.Lock()
	s.offline = offline
	s.print, s.nextPoll = print.Sum64(), time.Now().Add(pollMin)
	s.mu.Unlock()

	if s.a.stopped() {
		return // обход прерван: делать выводы о пропавших нельзя
	}
	inFailed := func(p string) bool {
		for k := pathKey(p); ; {
			if failed[k] {
				return true
			}
			up := filepath.Dir(k)
			if up == k {
				return false
			}
			k = up
		}
	}
	// Что известно базе
	known := map[string]*Movie{}
	var gone []*Movie
	st.mu.RLock()
	for _, m := range st.d.Movies {
		k := pathKey(m.Path)
		known[k] = m
		if !seen[k] {
			gone = append(gone, m)
		}
	}
	st.mu.RUnlock()

	s.set(func(x *ScanStatus) { x.Phase, x.Total = "Читаю описания и постеры", len(found) })
	sort.SliceStable(found, func(i, j int) bool { // сначала новые фильмы
		return known[pathKey(filepath.Join(found[i].dir.path, found[i].name))] == nil && known[pathKey(filepath.Join(found[j].dir.path, found[j].name))] != nil
	})
	for _, f := range found {
		if s.a.stopped() {
			return
		}
		s.update(f, known, &gone, okRoots, force)
		s.set(func(x *ScanStatus) { x.Done++ })
	}

	// Пропавшие: только помечаем. Если папку прочитать не удалось — вообще не трогаем.
	now := time.Now()
	st.change(true, func(d *Data) {
		keep := d.Config.KeepMissingDays
		total, miss := map[string]int{}, map[string]int{}
		for _, m := range d.Movies {
			total[m.LibID]++
		}
		for _, m := range gone {
			if d.Movies[m.ID] != m || seen[pathKey(m.Path)] {
				continue
			}
			if okRoots[pathKey(m.Root)] && !inFailed(m.Path) && !m.missing() {
				m.MissingSince = now
				logf("Файл не найден, фильм оставлен с пометкой: %s", m.Path)
			}
			if m.missing() {
				miss[m.LibID]++
			}
		}
		for id, m := range d.Movies {
			// Пропало больше половины раздела — это похоже на сбой, автоматически ничего не убираем
			if keep > 0 && m.missing() && okRoots[pathKey(m.Root)] && !inFailed(m.Path) && now.Sub(m.MissingSince) > time.Duration(keep)*24*time.Hour && miss[m.LibID]*2 < total[m.LibID] {
				logf("Файла нет больше %d дн., фильм убран: %s", keep, m.Path)
				stash(d, m)
				delete(d.Movies, id)
			}
		}
	})
	_ = st.save()
	if t := newsText(s.added, s.fixed); t != "" && s.a.mgr != nil {
		s.a.mgr.tell(s.a, t)
	}

	// Длительность, дорожки, сцены — отдельно, фильм уже виден в программе
	var todo []*Movie
	st.mu.RLock()
	for _, m := range st.d.Movies {
		if !m.missing() && m.ProbeSig != m.sig() {
			todo = append(todo, m)
		}
	}
	st.mu.RUnlock()
	sort.Slice(todo, func(i, j int) bool { return todo[i].ProbeTries < todo[j].ProbeTries })
	s.set(func(x *ScanStatus) {
		x.Phase, x.Done, x.Total = "Узнаю длительность и дорожки", 0, len(todo)
	})
	for _, m := range todo {
		s.mu.Lock()
		again := s.again
		s.mu.Unlock()
		if again || s.a.stopped() {
			break // пришёл новый запрос: сначала найдём новые фильмы
		}
		s.a.probeMovie(m.ID)
		s.set(func(x *ScanStatus) { x.Done++ })
	}
	_ = st.save()
	st.mu.RLock()
	n := len(st.d.Movies)
	st.mu.RUnlock()
	if force || !s.ran || len(s.added)+len(s.fixed)+len(todo) > 0 {
		logf("Сканирование закончено: файлов %d, фильмов в базе %d", len(found), n)
	}
	s.ran = true
}

func readSmall(p string, max int64) ([]byte, error) {
	return retryRead(func() ([]byte, error) {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return io.ReadAll(io.LimitReader(f, max))
	})
}

func (s *Scanner) update(f foundFile, known map[string]*Movie, gone *[]*Movie, okRoots map[string]bool, force bool) {
	st := s.a.st
	d := f.dir
	full := filepath.Join(d.path, f.name)
	k := pathKey(full)
	m := known[k]
	isNew, renewed := false, false
	if m == nil {
		// Файл переехал или переименована папка: узнаём фильм по имени и размеру
		for i, g := range *gone {
			if g != nil && g.Size == f.size && strings.EqualFold(g.fileName(), f.name) {
				m = g
				*gone = append((*gone)[:i:i], (*gone)[i+1:]...)
				logf("Фильм найден на новом месте: %s", full)
				break
			}
		}
		if m == nil {
			isNew = true
			m = &Movie{ID: hashID("movie:" + newID()), Added: time.Now(), LibID: f.lib}
		}
		known[k] = m
	}

	// Чтение файлов — без замка, запись в базу — под замком
	st.mu.RLock()
	old := *m
	st.mu.RUnlock()
	n := old
	n.Path, n.Root, n.LibID, n.Size, n.MTime = full, f.root, f.lib, f.size, f.mt
	if !n.MissingSince.IsZero() {
		logf("Файл снова на месте: %s", full)
		n.MissingSince = time.Time{}
	}
	base := strings.ToLower(strings.TrimSuffix(f.name, filepath.Ext(f.name)))
	single := d.vids == 1

	nfo := d.low[base+".nfo"]
	if nfo == "" && single {
		nfo = d.low["movie.nfo"]
		if nfo == "" {
			var all []string
			for l, nm := range d.low {
				if strings.HasSuffix(l, ".nfo") {
					all = append(all, nm)
				}
			}
			if len(all) == 1 {
				nfo = all[0]
			}
		}
	}
	if nfo != "" {
		p := filepath.Join(d.path, nfo)
		sig, _, _, err := d.entSig(nfo)
		if err == nil && (force || n.Nfo == nil || n.NfoSig != sig || n.NfoPath != p) {
			b, err := readSmall(p, 8<<20)
			if err != nil {
				s.warn(fmt.Sprintf("NFO не прочитан, попробую ещё раз при следующем сканировании: %s (%v)", p, err))
			} else if meta := parseNFO(b); meta == nil {
				s.warn("В NFO нет описания фильма: " + p)
			} else {
				if n.NfoSig != "" && n.NfoSig != sig && !n.Lock {
					n.Edit = nil // NFO изменили — он главнее прежней правки
				}
				if !isNew && n.NfoSig != sig {
					renewed = true
				}
				n.Nfo, n.NfoSig, n.NfoPath = meta, sig, p
			}
		}
	}
	// Если NFO исчез, прежнее описание остаётся

	pick := func(names ...string) (Img, bool) {
		for _, nm := range names {
			for _, e := range picExt {
				if real := d.low[nm+e]; real != "" {
					if sig, size, _, err := d.entSig(real); err == nil && size > 0 {
						return Img{filepath.Join(d.path, real), sig}, true
					}
				}
			}
		}
		return Img{}, false
	}
	own := func(a []string, common ...string) []string {
		if single {
			return append(a, common...)
		}
		return a
	}
	imgs := map[string]Img{}
	for k, v := range n.Images {
		imgs[k] = v
	}
	for t, names := range map[string][]string{
		"Primary":  own([]string{base + "-poster", base + "-cover", base}, "poster", "folder", "cover", "movie"),
		"Backdrop": own([]string{base + "-fanart", base + "-backdrop"}, "fanart", "backdrop", "background", "landscape"),
		"BoxRear":  own([]string{base + "-back", base + "-backcover", base + "-rear", base + "-boxrear"}, "back", "backcover", "boxrear", "cover-back"),
		"Disc":     own([]string{base + "-disc", base + "-discart"}, "disc", "discart", "cdart"),
		"Thumb":    own([]string{base + "-landscape", base + "-thumb"}, "thumb"),
	} {
		if i, ok := pick(names...); ok {
			imgs[t] = i
		}
	}
	n.Images = imgs

	real, ok := "", false
	for _, nm := range []string{".actors", "actors", ".actress", "actress", ".actresses", "actresses"} {
		if real, ok = d.sub[nm]; ok {
			break
		}
	}
	if ok {
		p := filepath.Join(d.path, real)
		sig := ""
		if fi, err := os.Stat(p); err == nil {
			sig = fmt.Sprint(p, fi.ModTime().Unix())
		}
		if force || isNew || sig == "" || sig != n.ActorsSig {
			if l, err := retryRead(func() ([]os.DirEntry, error) { return os.ReadDir(p) }); err == nil {
				ph := map[string]Img{}
				for _, e := range l {
					low := strings.ToLower(e.Name())
					ext := filepath.Ext(low)
					if fi, err := e.Info(); err == nil && fi.Size() > 0 && contains(picExt, ext) {
						ph[strings.ReplaceAll(strings.TrimSuffix(low, ext), " ", "_")] = Img{filepath.Join(p, e.Name()), fmt.Sprintf("%d-%d", fi.Size(), fi.ModTime().Unix())}
					}
				}
				n.ActorPhotos, n.ActorsSig = ph, sig
			}
		}
	}

	st.change(isNew, func(dt *Data) {
		// Пока читали файлы, фильм могли поправить через программу — эти поля берём свежие
		if m.Edit != nil && old.Edit != m.Edit {
			n.Edit = m.Edit
		}
		n.Uploaded, n.Fallback, n.Lock, n.ExtraSets, n.Added = m.Uploaded, m.Fallback, m.Lock, m.ExtraSets, m.Added
		n.Scenes, n.ScenesSig = m.Scenes, m.ScenesSig
		n.Probe, n.ProbeErr, n.ProbeSig, n.ProbeTries = m.Probe, m.ProbeErr, m.ProbeSig, m.ProbeTries
		*m = n
		if isNew {
			unstash(dt, m)
		}
		dt.Movies[m.ID] = m
	})
	if isNew {
		logf("Добавлен фильм: %s", full)
		mt := n.meta()
		s.added = append(s.added, mt.Title)
	} else if renewed {
		logf("Обновлено описание из NFO: %s", full)
		mt := n.meta()
		s.fixed = append(s.fixed, mt.Title)
	}
}

func contains(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

// stash сохраняет всё накопленное о фильме, чтобы при повторном добавлении ничего не потерялось
func stash(d *Data, m *Movie) {
	mt := m.meta()
	p := &Pending{File: m.fileName(), Title: mt.Title, Year: mt.Year, Added: m.Added, Edit: m.Edit, NfoSig: m.NfoSig,
		Sets: m.ExtraSets, Uploaded: m.Uploaded, Images: m.Fallback, Data: map[string]UserData{}}
	if m.Nfo != nil {
		p.Meta = m.Nfo
	} else {
		p.Meta = m.Imported
	}
	for uid, l := range d.UD {
		if u, ok := l[m.ID]; ok {
			p.Data[uid] = u
			delete(l, m.ID)
		}
	}
	d.Pending[newID()] = p
}

func unstash(d *Data, m *Movie) {
	mt := m.meta()
	best, score := "", 0
	for id, p := range d.Pending {
		sc := 0
		if p.File != "" && strings.EqualFold(p.File, m.fileName()) {
			sc = 3
		} else if stem(p.File) != "" && stem(p.File) == stem(m.fileName()) {
			sc = 2
		} else if p.Title != "" && norm(p.Title) == norm(mt.Title) && p.Year == mt.Year {
			sc = 1
		}
		if sc > score || sc == score && sc > 0 && id < best {
			best, score = id, sc
		}
	}
	if score == 0 {
		return
	}
	applyPending(d, m, d.Pending[best])
	delete(d.Pending, best)
}

func stem(s string) string {
	s = strings.ToLower(s)
	return strings.TrimSuffix(s, filepath.Ext(s))
}

func applyPending(d *Data, m *Movie, p *Pending) {
	if !p.Added.IsZero() {
		m.Added = p.Added
	}
	m.Imported = p.Meta
	if p.Edit != nil && (p.NfoSig == m.NfoSig || m.Nfo == nil) {
		m.Edit = p.Edit
	}
	m.ExtraSets = uniq(append(m.ExtraSets, p.Sets...))
	if len(p.Images) > 0 {
		m.Fallback = p.Images
	}
	if len(p.Uploaded) > 0 {
		m.Uploaded = p.Uploaded
	}
	for uid, u := range p.Data {
		if d.UD[uid] == nil {
			d.UD[uid] = map[string]UserData{}
		}
		if cur, ok := d.UD[uid][m.ID]; ok {
			if cur.LastPlay.After(u.LastPlay) {
				u.Pos, u.LastPlay, u.Played = cur.Pos, cur.LastPlay, cur.Played || u.Played
			}
			u.Fav = u.Fav || cur.Fav
		}
		d.UD[uid][m.ID] = u
	}
}
