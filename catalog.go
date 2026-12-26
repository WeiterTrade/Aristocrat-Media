package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Каталог: справочник фильмов, сериалов, мультфильмов и аниме на русском языке. Видео в нём нет.
// Готовый файл собирает GitHub (catalog_build.go), сервер скачивает его раз в сутки. Зрители
// обращаются только к серверу. Каталог один на всю программу, включается у каждого сервера отдельно.

const (
	catAgent   = "AristocratMedia/1.0 (https://github.com/WeiterTrade/aristocrat-media)"
	catDefault = "https://github.com/WeiterTrade/aristocrat-media/releases/download/catalog/"
	catImages  = "https://commons.wikimedia.org/wiki/Special:FilePath/"
)

type catInfo struct {
	catHead
	Sum  string `json:"sha256"`
	Size int64  `json:"size"`
}

type catText struct {
	off int64
	n   int32
}

type catItem struct {
	CatFilm
	year   int16
	genres []string
	lands  []string
	key    string
	text   catText
}

type catHuman struct {
	CatPerson
	key   string
	text  catText
	films []int32 // места в catData.films
}

type catFacet struct {
	Name  string
	Count int
}

type catData struct {
	head          catHead
	films         []*catItem // по известности
	byQ           map[int32]int32
	people        map[int32]*catHuman
	stars         []*catHuman // по числу фильмов, для поиска
	labels        map[int32]string
	genres, lands []catFacet
	order         map[string][]int32
	f             *os.File
	path          string
}

func (d *catData) read(t catText) string {
	if t.n == 0 {
		return ""
	}
	b := make([]byte, t.n)
	if _, err := d.f.ReadAt(b, t.off); err != nil {
		return ""
	}
	return string(b)
}

// Жанры в Викиданных названы вразнобой («фильм-драма», «драматический фильм»): сводим к привычным
var catGenres = []struct{ part, name string }{
	{"мелодрам", "Мелодрама"}, {"романтич", "Мелодрама"}, {"драм", "Драма"}, {"комед", "Комедия"}, {"боевик", "Боевик"}, {"экшен", "Боевик"}, {"триллер", "Триллер"},
	{"ужас", "Ужасы"}, {"хоррор", "Ужасы"}, {"слэшер", "Ужасы"}, {"фантаст", "Фантастика"}, {"киберпанк", "Фантастика"}, {"супергеро", "Фантастика"}, {"фэнтези", "Фэнтези"}, {"сказк", "Сказка"},
	{"кримин", "Криминал"}, {"гангстер", "Криминал"}, {"детектив", "Детектив"}, {"приключен", "Приключения"}, {"военн", "Военный"}, {"о войне", "Военный"}, {"историч", "Исторический"},
	{"биограф", "Биография"}, {"вестерн", "Вестерн"}, {"мюзикл", "Мюзикл"}, {"музыкальн", "Музыка"}, {"семейн", "Семейный"}, {"детск", "Детский"}, {"документ", "Документальный"},
	{"короткометр", "Короткометражный"}, {"спортивн", "Спорт"}, {"о спорте", "Спорт"}, {"нуар", "Нуар"}, {"эрот", "Эротика"}, {"боевых искусств", "Боевые искусства"}, {"катастроф", "Катастрофа"}, {"немо", "Немое кино"},
}

func catGenre(s string) []string {
	s = strings.ToLower(s)
	var o []string
	for _, g := range catGenres {
		if strings.Contains(s, g.part) && !(g.name == "Драма" && strings.Contains(s, "мелодрам")) && !contains(o, g.name) {
			o = append(o, g.name)
		}
	}
	return o
}

// loadCatalog читает файл каталога. Описания переписываются в отдельный файл и берутся с диска по одному:
// в памяти они заняли бы сотни мегабайт.
func loadCatalog(path, dir string) (*catData, error) {
	d := &catData{byQ: map[int32]int32{}, people: map[int32]*catHuman{}, labels: map[int32]string{}, order: map[string][]int32{}}
	d.path = filepath.Join(dir, "text-"+newID()[:8]+".bin")
	var err error
	if d.f, err = os.Create(d.path); err != nil {
		return nil, err
	}
	w := bufio.NewWriterSize(d.f, 1<<20)
	off := int64(0)
	text := func(s string) catText {
		n, _ := w.WriteString(s)
		t := catText{off, int32(n)}
		off += int64(n)
		return t
	}
	pool := map[string]string{}
	one := func(s string) string {
		if v, ok := pool[s]; ok {
			return v
		}
		pool[s] = s
		return s
	}
	gc, lc := map[string]int{}, map[string]int{}
	err = readCatalog(path, func(l *catLine) error {
		switch {
		case l.H != nil:
			d.head = *l.H
		case l.L != nil:
			for k, v := range l.L {
				d.labels[k] = v
			}
		case l.F != nil:
			x := &catItem{CatFilm: *l.F, text: text(l.F.Text)}
			x.Text = ""
			if len(x.Date) >= 4 {
				x.year = int16(atoi(x.Date[:4]))
			}
			for _, g := range x.Genre {
				for _, n := range catGenre(d.labels[g]) {
					if !contains(x.genres, n) {
						x.genres = append(x.genres, one(n))
					}
				}
			}
			for _, c := range x.Land {
				if n := d.labels[c]; n != "" {
					x.lands = append(x.lands, one(n))
				}
			}
			for _, g := range x.genres {
				gc[g]++
			}
			for _, c := range x.lands {
				lc[c]++
			}
			x.Genre, x.Land = nil, nil
			x.key = searchNorm(x.Title)
			if x.Orig != "" {
				x.key += "\n" + searchNorm(x.Orig)
			}
			d.films = append(d.films, x)
		case l.P != nil:
			h := &catHuman{CatPerson: *l.P, text: text(l.P.Text)}
			h.Text, h.key = "", searchNorm(h.Name)
			d.people[h.Q] = h
		}
		return nil
	})
	if e := w.Flush(); err == nil {
		err = e
	}
	if err == nil && len(d.films) == 0 {
		err = errors.New("каталог пуст")
	}
	if err != nil {
		d.drop()
		return nil, err
	}
	sort.Slice(d.films, func(i, j int) bool {
		if d.films[i].Pop != d.films[j].Pop {
			return d.films[i].Pop > d.films[j].Pop
		}
		return d.films[i].Q < d.films[j].Q
	})
	for i, f := range d.films {
		d.byQ[f.Q] = int32(i)
		add := func(p int32) {
			if h := d.people[p]; h != nil && (len(h.films) == 0 || h.films[len(h.films)-1] != int32(i)) {
				h.films = append(h.films, int32(i))
			}
		}
		for _, p := range f.Dir {
			add(p)
		}
		for _, p := range f.Wr {
			add(p)
		}
		for _, c := range f.Cast {
			add(c.P)
		}
	}
	for _, h := range d.people {
		if len(h.films) > 0 {
			d.stars = append(d.stars, h)
		}
	}
	sort.Slice(d.stars, func(i, j int) bool {
		if len(d.stars[i].films) != len(d.stars[j].films) {
			return len(d.stars[i].films) > len(d.stars[j].films)
		}
		return d.stars[i].Q < d.stars[j].Q
	})
	facets := func(m map[string]int, min int) []catFacet {
		o := []catFacet{}
		for k, n := range m {
			if n >= min {
				o = append(o, catFacet{k, n})
			}
		}
		sort.Slice(o, func(i, j int) bool { return norm(o[i].Name) < norm(o[j].Name) })
		return o
	}
	min := 1
	if len(d.films) > 5000 {
		min = 10
	}
	d.genres, d.lands = facets(gc, min), facets(lc, min)
	today := time.Now().Format("2006-01-02")
	mk := func(name string, less func(a, b *catItem) int) {
		l := make([]int32, len(d.films))
		for i := range l {
			l[i] = int32(i)
		}
		sort.SliceStable(l, func(i, j int) bool { return less(d.films[l[i]], d.films[l[j]]) < 0 })
		d.order[name] = l
	}
	last := func(a, b *catItem) (int, bool) { // без даты — всегда в конце
		if (a.Date == "") != (b.Date == "") {
			if a.Date == "" {
				return 1, true
			}
			return -1, true
		}
		return 0, a.Date == ""
	}
	mk("new", func(a, b *catItem) int {
		if n, ok := last(a, b); ok {
			return n
		}
		if x, y := a.Date > today, b.Date > today; x != y { // ещё не вышедшее — после вышедшего
			if x {
				return 1
			}
			return -1
		}
		return strings.Compare(b.Date, a.Date)
	})
	mk("old", func(a, b *catItem) int {
		if n, ok := last(a, b); ok {
			return n
		}
		return strings.Compare(a.Date, b.Date)
	})
	mk("name", func(a, b *catItem) int { return naturalCmp(a.key, b.key) })
	return d, nil
}

func (d *catData) drop() {
	_ = d.f.Close()
	_ = os.Remove(d.path)
}

// Catalog скачивает и держит каталог
type Catalog struct {
	dir   string
	m     *Manager
	cur   atomic.Pointer[catData]
	kick  chan struct{}
	mu    sync.Mutex
	state string
	err   string
	next  time.Time
	img   chan struct{}
	bad   map[string]time.Time
	imgs  string // откуда картинки
}

func newCatalog(m *Manager) *Catalog {
	return &Catalog{dir: filepath.Join(m.dir, "catalog"), m: m, kick: make(chan struct{}, 1), img: make(chan struct{}, 3), bad: map[string]time.Time{}, imgs: catImages}
}

func (c *Catalog) say(state, err string) { c.mu.Lock(); c.state, c.err = state, err; c.mu.Unlock() }

func (c *Catalog) wake(now bool) {
	if now {
		c.mu.Lock()
		c.next = time.Time{}
		c.mu.Unlock()
	}
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

func (c *Catalog) wanted() bool {
	l, _ := c.m.apps.Load().([]*App)
	for _, a := range l {
		if a != nil && a.catalogOn() {
			return true
		}
	}
	return false
}

func (a *App) catalogOn() bool {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	return a.st.d.Config.Catalog
}

func (c *Catalog) loop() {
	t := time.NewTicker(10 * time.Minute)
	for {
		c.step()
		select {
		case <-c.kick:
		case <-t.C:
		}
	}
}

func (c *Catalog) step() {
	if !c.wanted() {
		if d := c.cur.Swap(nil); d != nil {
			time.AfterFunc(time.Minute, d.drop)
		}
		return
	}
	file := filepath.Join(c.dir, "catalog.jsonl.gz")
	if c.cur.Load() == nil {
		if err := os.MkdirAll(filepath.Join(c.dir, "img"), 0o755); err != nil {
			c.say("", err.Error())
			return
		}
		if old, _ := filepath.Glob(filepath.Join(c.dir, "text-*.bin")); old != nil { // от прошлого запуска
			for _, p := range old {
				_ = os.Remove(p)
			}
		}
		if exists(file) {
			c.use(file)
		}
	}
	c.mu.Lock()
	due := time.Now().After(c.next)
	c.mu.Unlock()
	if !due {
		return
	}
	err := c.update(file)
	next, msg := 24*time.Hour, ""
	if err != nil {
		next, msg = time.Hour, err.Error()
		logf("Каталог не обновлён: %v", err)
	}
	c.mu.Lock()
	c.next = time.Now().Add(next)
	c.mu.Unlock()
	c.say("", msg)
	c.trim()
}

func (c *Catalog) use(file string) bool {
	c.say("Открываю каталог", "")
	d, err := loadCatalog(file, c.dir)
	if err != nil {
		logf("Каталог не читается: %v", err)
		c.say("", err.Error())
		return false
	}
	if old := c.cur.Swap(d); old != nil {
		time.AfterFunc(time.Minute, old.drop) // кто-то ещё может читать описание
	}
	c.say("", "")
	logf("Каталог: записей %d, людей %d", len(d.films), len(d.people))
	return true
}

func (c *Catalog) base() string {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	if u := c.m.cfg.CatalogURL; u != "" {
		return strings.TrimRight(u, "/") + "/"
	}
	return catDefault
}

func catGet(u string, wait time.Duration) (*http.Response, error) {
	r, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("User-Agent", catAgent)
	res, err := (&http.Client{Timeout: wait}).Do(r)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, fmt.Errorf("ответ %d", res.StatusCode)
	}
	return res, nil
}

func (c *Catalog) update(file string) error {
	c.say("Проверяю обновление", "")
	base := c.base()
	res, err := catGet(base+"catalog.json", time.Minute)
	if err != nil {
		if strings.Contains(err.Error(), "404") {
			return errors.New("готового каталога на GitHub пока нет: первая сборка занимает несколько часов")
		}
		return fmt.Errorf("не открывается %s: %v", base, err)
	}
	var i catInfo
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&i)
	res.Body.Close()
	if err != nil || len(i.Sum) != 64 || i.Size <= 0 || i.Size > 2<<30 {
		return errors.New("сведения о каталоге не читаются")
	}
	if sum, _, err := fileSum(file); err == nil && sum == i.Sum && c.cur.Load() != nil {
		return nil
	}
	c.say(fmt.Sprintf("Скачиваю каталог, %d МБ", i.Size>>20+1), "")
	if res, err = catGet(base+"catalog.jsonl.gz", time.Hour); err != nil {
		return err
	}
	defer res.Body.Close()
	tmp := file + ".new"
	defer os.Remove(tmp)
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, io.LimitReader(res.Body, i.Size+1))
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return fmt.Errorf("каталог не скачался: %v", err)
	}
	if sum, _, _ := fileSum(tmp); sum != i.Sum {
		return errors.New("каталог скачался с ошибкой, попробую через час")
	}
	if !c.use(tmp) {
		return errors.New("скачанный каталог не читается, остался прежний")
	}
	_ = os.Remove(file)
	return os.Rename(tmp, file)
}

// trim держит картинки каталога в пределах 1 ГБ
func (c *Catalog) trim() {
	l, err := os.ReadDir(filepath.Join(c.dir, "img"))
	if err != nil {
		return
	}
	var fi []os.FileInfo
	total := int64(0)
	for _, e := range l {
		if i, err := e.Info(); err == nil {
			fi = append(fi, i)
			total += i.Size()
		}
	}
	sort.Slice(fi, func(i, j int) bool { return fi[i].ModTime().Before(fi[j].ModTime()) })
	for _, i := range fi {
		if total <= 1<<30 {
			break
		}
		if os.Remove(filepath.Join(c.dir, "img", i.Name())) == nil {
			total -= i.Size()
		}
	}
}

// image отдаёт картинку с Викисклада через сервер: сами зрители туда не обращаются
func (c *Catalog) image(w http.ResponseWriter, r *http.Request, id string) {
	d := c.cur.Load()
	if d == nil || len(id) < 2 {
		http.NotFound(w, r)
		return
	}
	n, name := int32(atoi(id[1:])), ""
	if i, ok := d.byQ[n]; ok && id[0] == 'f' {
		name = d.films[i].Img
	} else if p := d.people[n]; p != nil && id[0] == 'p' {
		name = p.Img
	}
	if name == "" {
		http.NotFound(w, r)
		return
	}
	f := filepath.Join(c.dir, "img", hashID(name))
	if !exists(f) {
		c.mu.Lock()
		wait := time.Since(c.bad[name]) < time.Hour
		c.mu.Unlock()
		if wait {
			http.NotFound(w, r)
			return
		}
		select {
		case c.img <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		err := c.fetch(f, name)
		<-c.img
		if err != nil {
			c.mu.Lock()
			if len(c.bad) > 5000 {
				c.bad = map[string]time.Time{}
			}
			c.bad[name] = time.Now()
			c.mu.Unlock()
			http.NotFound(w, r)
			return
		}
	}
	b, err := os.ReadFile(f)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=604800")
	w.Header().Set("Content-Type", http.DetectContentType(b))
	_, _ = w.Write(b)
}

func (c *Catalog) fetch(f, name string) error {
	if exists(f) {
		return nil
	}
	res, err := catGet(c.imgs+url.PathEscape(strings.ReplaceAll(name, " ", "_"))+"?width=500", 40*time.Second)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err
	}
	switch http.DetectContentType(b) {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
	default:
		return errors.New("не картинка")
	}
	t := f + "." + newID()[:6]
	if err := os.WriteFile(t, b, 0o644); err != nil {
		return err
	}
	return os.Rename(t, f)
}

func (c *Catalog) info() M {
	c.mu.Lock()
	defer c.mu.Unlock()
	o := M{"Ready": false, "State": c.state, "Error": c.err}
	if d := c.cur.Load(); d != nil {
		o["Ready"], o["Built"], o["Films"], o["People"], o["Waiting"] = true, d.head.Built, len(d.films), len(d.people), d.head.Waiting
	}
	return o
}

// owned связывает каталог с фильмами на сервере: по номеру IMDb или по названию и году
func (a *App) owned(u *User) map[string]string {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	o := map[string]string{}
	for id, m := range a.st.d.Movies {
		if !u.sees(m) || m.missing() {
			continue
		}
		if m.Link != nil {
			if !m.Link.Hide {
				o["cat:"+strconv.Itoa(int(m.Link.Cat))] = id
			}
			continue
		}
		mt := m.meta()
		for k, v := range mt.IDs {
			if strings.EqualFold(k, "imdb") && v != "" {
				o[v] = id
			}
		}
		for _, t := range []string{mt.Title, mt.OrigTitle} {
			if k := searchNorm(t); k != "" && mt.Year > 0 {
				o[k+"|"+strconv.Itoa(mt.Year)] = id
			}
		}
	}
	return o
}

func (f *catItem) movie(own map[string]string) string {
	if id := f.file(own); id != "" {
		return id
	}
	return own["cat:"+strconv.Itoa(int(f.Q))]
}

// file — свой файл этого фильма
func (f *catItem) file(own map[string]string) string {
	if len(own) == 0 {
		return ""
	}
	if id := own[f.Imdb]; f.Imdb != "" && id != "" {
		return id
	}
	if f.Kind == kSeries || f.year == 0 {
		return ""
	}
	for _, t := range strings.Split(f.key, "\n") {
		if id := own[t+"|"+strconv.Itoa(int(f.year))]; id != "" {
			return id
		}
	}
	return ""
}

var catKinds = map[int8]string{kFilm: "Фильм", kSeries: "Сериал", kCartoon: "Мультфильм", kAnime: "Аниме"}

// poster — свой постер записи каталога
func (a *App) poster(id string) (Img, bool) {
	if len(id) < 2 || id[0] != 'f' {
		return Img{}, false
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	im, ok := a.st.d.Posters[int32(atoi(id[1:]))]
	return im, ok
}

// posters: загруженный постер важнее, потом постер из папки фильма, потом фото с Викисклада
func (a *App) posters(l []M) []M {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	for _, o := range l {
		q := o["Id"].(int32)
		p := ""
		if im, ok := a.st.d.Posters[q]; ok {
			p = fmt.Sprintf("/Catalog/Image/f%d?tag=%s", q, im.Sig)
			o["OwnPoster"] = true
		} else if id, _ := o["MovieId"].(string); id != "" && a.st.d.Movies[id] != nil {
			if im, ok := a.st.d.Movies[id].image("Primary"); ok {
				p = "/Items/" + id + "/Images/Primary?maxHeight=440&tag=" + im.Sig
			}
		}
		if p == "" && o["Image"] == true {
			p = fmt.Sprintf("/Catalog/Image/f%d", q)
		}
		o["Poster"] = p
	}
	return l
}

func (a *App) linkExt(id string) string {
	if m, ok := a.snap(id); ok {
		return m.ext()
	}
	return ""
}

func (f *catItem) dto(own map[string]string) M {
	o := M{"Id": f.Q, "Name": f.Title, "OriginalTitle": f.Orig, "Year": f.year, "Kind": catKinds[f.Kind], "Genres": nn(f.genres), "Countries": nn(f.lands), "Image": f.Img != ""}
	if id := f.movie(own); id != "" {
		o["MovieId"] = id
	}
	return o
}

// catalog — /Catalog…: список с отборами, карточки фильмов и людей
func (a *App) catalog(w http.ResponseWriter, r *http.Request, s []string, q map[string]string, u *User) {
	if a.mgr == nil || a.mgr.cat == nil {
		http.NotFound(w, r)
		return
	}
	op, id := "", int32(0)
	if len(s) > 1 {
		op = s[1]
	}
	if len(s) > 2 {
		id = int32(atoi(s[2]))
	}
	on := a.catalogOn()
	c := a.mgr.cat
	if op == "state" {
		o := c.info()
		o["On"] = on
		if d := c.cur.Load(); d != nil && on {
			o["Genres"], o["Countries"] = d.genres, d.lands
		}
		writeJSON(w, o)
		return
	}
	d := c.cur.Load()
	if !on {
		http.Error(w, "Каталог на этом сервере выключен", 404)
		return
	}
	if d == nil {
		http.Error(w, "Каталог ещё загружается", 503)
		return
	}
	wiki := func(art string) string {
		if art == "" {
			return ""
		}
		return "https://ru.wikipedia.org/wiki/" + url.PathEscape(strings.ReplaceAll(art, " ", "_"))
	}
	file := func(img string) string {
		if img == "" {
			return ""
		}
		return "https://commons.wikimedia.org/wiki/File:" + url.PathEscape(strings.ReplaceAll(img, " ", "_"))
	}
	person := func(p int32, role string) M {
		h := d.people[p]
		if h == nil {
			return nil
		}
		return M{"Id": h.Q, "Name": h.Name, "Role": role, "Image": h.Img != "", "Films": len(h.films)}
	}
	list := func(l []int32) []M {
		o := []M{}
		for _, p := range l {
			if x := person(p, ""); x != nil {
				o = append(o, x)
			}
		}
		return o
	}
	switch op {
	case "import":
		a.importAPI(w, r, d, len(s) > 2 && s[2] == "apply", u)
	case "film":
		i, ok := d.byQ[id]
		if !ok {
			http.Error(w, "В каталоге такого нет", 404)
			return
		}
		f := d.films[i]
		if len(s) > 3 {
			x := ""
			if len(s) > 4 {
				x = s[4]
			}
			a.linkAPI(w, r, d, f, s[3], x, u)
			return
		}
		o := a.posters([]M{f.dto(a.owned(u))})[0]
		o["Videos"] = a.videos(f, u)
		if f.KP != "" && atoi(f.KP) > 0 {
			t := "film"
			if f.Kind == kSeries {
				t = "series"
			}
			o["Kinopoisk"] = "https://www.kinopoisk.ru/" + t + "/" + f.KP + "/"
		}
		cast := []M{}
		for _, c := range f.Cast {
			if x := person(c.P, d.labels[c.R]); x != nil {
				cast = append(cast, x)
			}
		}
		o["Overview"], o["Date"], o["Minutes"], o["Imdb"] = d.read(f.text), f.Date, f.Min, f.Imdb
		o["Directors"], o["Writers"], o["Cast"], o["Wiki"], o["ImagePage"] = list(f.Dir), list(f.Wr), cast, wiki(f.Art), file(f.Img)
		writeJSON(w, o)
	case "person":
		h := d.people[id]
		if h == nil {
			http.Error(w, "В каталоге такого человека нет", 404)
			return
		}
		own := a.owned(u)
		films := []M{}
		l := append([]int32{}, h.films...)
		sort.SliceStable(l, func(i, j int) bool { return d.films[l[i]].Date > d.films[l[j]].Date })
		for _, i := range l {
			films = append(films, d.films[i].dto(own))
		}
		writeJSON(w, M{"Id": h.Q, "Name": h.Name, "Birth": h.Birth, "Death": h.Death, "Place": d.labels[h.Place], "Overview": d.read(h.text), "Image": h.Img != "", "Wiki": wiki(h.Art), "ImagePage": file(h.Img), "Items": a.posters(films)})
	case "":
		start, limit := atoi(q["startindex"]), atoi(q["limit"])
		if start < 0 {
			start = 0
		}
		if limit <= 0 || limit > 200 {
			limit = 60
		}
		kind, from, to := int8(atoi(q["kind"])), int16(atoi(q["from"])), int16(atoi(q["to"]))
		term, own := searchNorm(q["search"]), a.owned(u)
		order := d.order[q["sort"]]
		var exact, begin, rest []int32
		for n := range d.films {
			i := int32(n)
			if order != nil {
				i = order[n]
			}
			f := d.films[i]
			if kind != 0 && f.Kind != kind || from != 0 && f.year < from || to != 0 && (f.year > to || f.year == 0) || q["genre"] != "" && !contains(f.genres, q["genre"]) || q["country"] != "" && !contains(f.lands, q["country"]) {
				continue
			}
			if q["video"] == "1" && f.movie(own) == "" {
				continue
			}
			if term == "" {
				rest = append(rest, i)
				continue
			}
			best := 0
			for _, k := range strings.Split(f.key, "\n") {
				if k == term {
					best = 3
				} else if best < 2 && strings.HasPrefix(k, term) {
					best = 2
				} else if best < 1 && strings.Contains(k, term) {
					best = 1
				}
			}
			switch best {
			case 3:
				exact = append(exact, i)
			case 2:
				begin = append(begin, i)
			case 1:
				rest = append(rest, i)
			}
		}
		l := append(append(exact, begin...), rest...)
		o, items, pp := M{"Total": len(l), "StartIndex": start}, []M{}, []M{}
		for i := start; i < len(l) && i < start+limit; i++ {
			items = append(items, d.films[l[i]].dto(own))
		}
		if len([]rune(term)) > 2 && start == 0 {
			for _, h := range d.stars {
				if strings.Contains(h.key, term) {
					if pp = append(pp, person(h.Q, "")); len(pp) == 12 {
						break
					}
				}
			}
		}
		o["Items"], o["People"] = a.posters(items), pp
		writeJSON(w, o)
	default:
		http.NotFound(w, r)
	}
}

// admin — включить у сервера, обновить сейчас, другой адрес
func (c *Catalog) admin(a *App, w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		o := c.info()
		c.m.mu.Lock()
		o["On"], o["URL"] = a.catalogOn(), c.m.cfg.CatalogURL
		c.m.mu.Unlock()
		writeJSON(w, o)
		return
	}
	var b struct {
		On, Now bool
		URL     *string
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil {
		http.Error(w, "bad json", 400)
		return
	}
	now := b.Now
	if b.URL != nil {
		v := strings.TrimSpace(*b.URL)
		if x, err := url.Parse(v); v != "" && (err != nil || x.Scheme != "https" && x.Scheme != "http" || x.Host == "") {
			http.Error(w, "Адрес должен начинаться с https://", 400)
			return
		}
		c.m.mu.Lock()
		now = now || c.m.cfg.CatalogURL != v
		c.m.cfg.CatalogURL = v
		err := c.m.save()
		c.m.mu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	a.st.change(false, func(d *Data) { d.Config.Catalog = b.On })
	_ = a.st.save()
	c.wake(now)
	w.WriteHeader(204)
}
