package main

import (
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Сборщик каталога: список статей русской Википедии о фильмах, сериалах, мультфильмах и аниме,
// актёры, роли и даты из Викиданных. Запускается на GitHub (.github/workflows/catalog.yml),
// сервер только скачивает готовый файл. Прошлый каталог служит памятью: заново берётся лишь новое.

// Виды записей каталога
const (
	kFilm = iota + 1
	kSeries
	kCartoon
	kAnime
)

// CatFilm — запись каталога; люди, жанры, страны и роли указаны номерами Викиданных
type CatFilm struct {
	Q     int32     `json:"q"`
	Kind  int8      `json:"k"`
	Title string    `json:"t"`
	Orig  string    `json:"o,omitempty"`
	Art   string    `json:"a"` // статья в Википедии
	Date  string    `json:"d,omitempty"`
	Min   int16     `json:"m,omitempty"`
	Pop   int16     `json:"n,omitempty"` // в скольких разделах Википедии есть статья
	Imdb  string    `json:"i,omitempty"`
	Img   string    `json:"p,omitempty"`
	KP    string    `json:"kp,omitempty"` // номер на Кинопоиске
	Genre []int32   `json:"g,omitempty"`
	Land  []int32   `json:"c,omitempty"`
	Dir   []int32   `json:"dir,omitempty"`
	Wr    []int32   `json:"wr,omitempty"`
	Cast  []CatRole `json:"cast,omitempty"`
	Text  string    `json:"x,omitempty"`
	Upd   int32     `json:"u,omitempty"` // день обновления; 0 — подробности ещё не получены
	TUpd  int32     `json:"v,omitempty"` // то же для описания
}

type CatRole struct {
	P int32 `json:"p"`
	R int32 `json:"r,omitempty"`
}

type CatPerson struct {
	Q     int32  `json:"q"`
	Name  string `json:"t"`
	Art   string `json:"a,omitempty"`
	Birth string `json:"b,omitempty"`
	Death string `json:"d,omitempty"`
	Place int32  `json:"l,omitempty"`
	Img   string `json:"p,omitempty"`
	Text  string `json:"x,omitempty"`
	TUpd  int32  `json:"v,omitempty"`
}

type catHead struct {
	Format  int   `json:"format"`
	Built   int64 `json:"built"`
	Films   int   `json:"films"`
	People  int   `json:"people"`
	Waiting int   `json:"waiting"` // сколько записей ещё без подробностей
}

// catLine — строка файла каталога: заполнено одно из полей
type catLine struct {
	H *catHead         `json:"h,omitempty"`
	F *CatFilm         `json:"f,omitempty"`
	P *CatPerson       `json:"p,omitempty"`
	L map[int32]string `json:"l,omitempty"`
}

// readCatalog разбирает файл построчно, чтобы не держать его в памяти целиком
func readCatalog(path string, each func(*catLine) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := gzip.NewReader(bufio.NewReaderSize(f, 1<<20))
	if err != nil {
		return err
	}
	d := json.NewDecoder(bufio.NewReaderSize(z, 1<<20))
	for n := 0; ; n++ {
		var l catLine
		if err := d.Decode(&l); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if n == 0 && (l.H == nil || l.H.Format != 1) {
			return errors.New("незнакомый формат каталога, обновите программу")
		}
		if err := each(&l); err != nil {
			return err
		}
	}
}

var errList = errors.New("список фильмов не составлен")

type catBuilder struct {
	wiki, data string // адреса API
	c          http.Client
	pause      time.Duration
	last       time.Time
	films      map[int32]*CatFilm
	people     map[int32]*CatPerson
	labels     map[int32]string
	today      int32
	refresh    int // сколько старых записей обновить за запуск
}

func (b *catBuilder) post(api string, q url.Values, out any) error {
	q.Set("format", "json")
	q.Set("formatversion", "2")
	body := q.Encode()
	var err error
	for try := 0; try < 14; try++ {
		if d := b.pause - time.Since(b.last); d > 0 {
			time.Sleep(d)
		}
		b.last = time.Now()
		wait := time.Duration(5<<uint(try%6)) * time.Second
		err = func() error {
			r, err := http.NewRequest("POST", api, strings.NewReader(body))
			if err != nil {
				return err
			}
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("User-Agent", catAgent)
			res, err := b.c.Do(r)
			if err != nil {
				return err
			}
			defer res.Body.Close()
			if s, e := strconv.Atoi(res.Header.Get("Retry-After")); e == nil && s < 600 && time.Duration(s)*time.Second > wait {
				wait = time.Duration(s) * time.Second // меньше своей паузы не ждём: иначе попытки кончатся за минуту
			}
			raw, err := io.ReadAll(io.LimitReader(res.Body, 256<<20))
			if err != nil {
				return err
			}
			if res.StatusCode != 200 {
				return fmt.Errorf("ответ %d: %.200s", res.StatusCode, raw)
			}
			var e struct {
				Error *struct{ Code, Info string }
			}
			if err := json.Unmarshal(raw, &e); err != nil {
				return err
			}
			if e.Error != nil {
				return fmt.Errorf("%s: %s", e.Error.Code, e.Error.Info)
			}
			err = json.Unmarshal(raw, out)
			var te *json.UnmarshalTypeError
			if errors.As(err, &te) { // пустой список приходит как [] вместо {} — остальное уже разобрано
				err = nil
			}
			return err
		}()
		if err == nil {
			return nil
		}
		if wait > 2*time.Minute {
			wait = 2 * time.Minute
		}
		if b.pause == 0 { // тест
			wait = time.Millisecond
		}
		logf("Повтор запроса: %v", err)
		time.Sleep(wait)
	}
	return err
}

// Карточки статей. Аниме первым: у части статей есть и карточка аниме, и карточка фильма
var catTemplates = []struct {
	name string
	kind int8
}{
	{"Карточка аниманга/Аниме", kAnime}, {"Мультфильм", kCartoon}, {"Мультсериал", kCartoon},
	{"Телесериал", kSeries}, {"Фильм", kFilm}, {"Телефильм", kFilm},
}

func qid(s string) int32 {
	if len(s) < 2 || s[0] != 'Q' {
		return 0
	}
	n, _ := strconv.ParseInt(s[1:], 10, 32)
	return int32(n)
}

// list собирает все статьи с нужными карточками
func (b *catBuilder) list() error {
	type page struct {
		q    int32
		art  string
		kind int8
	}
	seen := map[int32]page{}
	for _, t := range catTemplates {
		n, cont := 0, map[string]string{}
		for {
			q := url.Values{"action": {"query"}, "generator": {"embeddedin"}, "geititle": {"Шаблон:" + t.name}, "geinamespace": {"0"}, "geifilterredir": {"nonredirects"}, "geilimit": {"500"}, "prop": {"pageprops"}, "ppprop": {"wikibase_item"}}
			for k, v := range cont {
				q.Set(k, v)
			}
			var r struct {
				Continue map[string]string
				Query    struct {
					Pages []struct {
						Title     string
						Pageprops struct {
							Item string `json:"wikibase_item"`
						}
					}
				}
			}
			if err := b.post(b.wiki, q, &r); err != nil {
				return fmt.Errorf("список «%s»: %v", t.name, err)
			}
			for _, p := range r.Query.Pages {
				id := qid(p.Pageprops.Item)
				if id == 0 {
					continue
				}
				n++
				if _, ok := seen[id]; !ok {
					seen[id] = page{id, p.Title, t.kind}
				}
			}
			if len(r.Continue) == 0 {
				break
			}
			cont = r.Continue
		}
		logf("«%s»: %d", t.name, n)
		if n == 0 {
			return fmt.Errorf("в Википедии не нашлось статей с карточкой «%s»: возможно, её переименовали", t.name)
		}
	}
	if len(b.films) > 0 && len(seen) < len(b.films)*9/10 {
		return fmt.Errorf("список подозрительно короткий: %d вместо %d", len(seen), len(b.films))
	}
	for id := range b.films {
		if _, ok := seen[id]; !ok {
			delete(b.films, id)
		}
	}
	for id, p := range seen {
		f := b.films[id]
		if f == nil {
			f = &CatFilm{Q: id}
			b.films[id] = f
		}
		if f.Art != p.art {
			f.TUpd = 0
		}
		f.Art, f.Kind, f.Title = p.art, p.kind, cleanArt(p.art)
	}
	return nil
}

// cleanArt: «Брат (фильм, 1997)» → «Брат»
func cleanArt(s string) string {
	if i := strings.LastIndex(s, " ("); i > 0 && strings.HasSuffix(s, ")") {
		return s[:i]
	}
	return s
}

type wbSnak struct {
	Datavalue struct{ Value json.RawMessage }
}
type wbClaim struct {
	Mainsnak   wbSnak
	Rank       string
	Qualifiers map[string][]wbSnak
}
type wbEntity struct {
	Labels    map[string]struct{ Value string }
	Claims    map[string][]wbClaim
	Sitelinks map[string]struct{ Title string }
}

func (s wbSnak) item() int32 {
	var v struct{ ID string }
	_ = json.Unmarshal(s.Datavalue.Value, &v)
	return qid(v.ID)
}
func (s wbSnak) str() string {
	var v string
	_ = json.Unmarshal(s.Datavalue.Value, &v)
	return v
}

// day — дата; неточные даты обрезаются до года или месяца
func (s wbSnak) day() string {
	var v struct {
		Time      string
		Precision int
	}
	_ = json.Unmarshal(s.Datavalue.Value, &v)
	if len(v.Time) < 11 || v.Time[0] != '+' || v.Precision < 9 {
		return ""
	}
	switch v.Precision {
	case 9:
		return v.Time[1:5]
	case 10:
		return v.Time[1:8]
	}
	return v.Time[1:11]
}

func (e *wbEntity) all(p string) []wbClaim {
	var l, best []wbClaim
	for _, c := range e.Claims[p] {
		if c.Rank == "preferred" {
			best = append(best, c)
		} else if c.Rank != "deprecated" {
			l = append(l, c)
		}
	}
	return append(best, l...)
}
func (e *wbEntity) items(p string, max int) []int32 {
	var o []int32
	for _, c := range e.all(p) {
		if v := c.Mainsnak.item(); v != 0 && len(o) < max {
			o = append(o, v)
		}
	}
	return o
}
func (e *wbEntity) first(p string) string {
	for _, c := range e.all(p) {
		if v := c.Mainsnak.str(); v != "" {
			return v
		}
	}
	return ""
}
func (e *wbEntity) date(ps ...string) string {
	for _, p := range ps {
		m := ""
		for _, c := range e.all(p) {
			// «1999» и «1999-03-31» — один год: точная дата лучше
			if v := c.Mainsnak.day(); v != "" && (m == "" || v < m && !strings.HasPrefix(m, v) || strings.HasPrefix(v, m)) {
				m = v
			}
		}
		if m != "" {
			return m
		}
	}
	return ""
}
func (e *wbEntity) label() string {
	for _, l := range []string{"ru", "mul", "en"} {
		if v := e.Labels[l].Value; v != "" {
			return v
		}
	}
	return ""
}

func (b *catBuilder) entities(ids []int32, props string, each func(int32, *wbEntity)) error {
	var s []string
	for _, i := range ids {
		s = append(s, "Q"+strconv.Itoa(int(i)))
	}
	var r struct{ Entities map[string]*wbEntity }
	q := url.Values{"action": {"wbgetentities"}, "ids": {strings.Join(s, "|")}, "props": {props}, "languages": {"ru|en|mul"}}
	if err := b.post(b.data, q, &r); err != nil {
		return err
	}
	for i, id := range ids {
		if e := r.Entities[s[i]]; e != nil {
			each(id, e)
		}
	}
	return nil
}

func (b *catBuilder) fillFilm(f *CatFilm, e *wbEntity) {
	f.Upd = b.today
	f.Date, f.Imdb, f.Img = e.date("P577", "P580", "P571"), e.first("P345"), e.first("P18")
	f.KP = e.first("P2603")
	f.Genre, f.Land, f.Dir, f.Wr = e.items("P136", 8), e.items("P495", 6), e.items("P57", 6), e.items("P58", 6)
	f.Pop, f.Min, f.Orig = 0, 0, ""
	for s := range e.Sitelinks {
		if strings.HasSuffix(s, "wiki") && s != "commonswiki" {
			f.Pop++
		}
	}
	for _, c := range e.all("P1476") {
		var v struct{ Text string }
		_ = json.Unmarshal(c.Mainsnak.Datavalue.Value, &v)
		if f.Orig = v.Text; f.Orig != "" {
			break
		}
	}
	if f.Orig == "" {
		if f.Orig = e.Labels["en"].Value; f.Orig == "" {
			f.Orig = e.Labels["mul"].Value
		}
	}
	if f.Orig == f.Title {
		f.Orig = ""
	}
	for _, c := range e.all("P2047") {
		var v struct{ Amount, Unit string }
		_ = json.Unmarshal(c.Mainsnak.Datavalue.Value, &v)
		n, err := strconv.ParseFloat(strings.TrimPrefix(v.Amount, "+"), 64)
		if strings.HasSuffix(v.Unit, "/Q11574") { // секунды
			n /= 60
		} else if strings.HasSuffix(v.Unit, "/Q25235") { // часы
			n *= 60
		} else if !strings.HasSuffix(v.Unit, "/Q7727") {
			continue
		}
		if err == nil && n >= 1 && n < 3000 {
			f.Min = int16(n + .5)
			break
		}
	}
	type rl struct {
		CatRole
		n int
	}
	var cast []rl
	seen := map[int32]bool{}
	for _, p := range []string{"P161", "P725"} { // актёры, затем озвучивание
		for i, c := range e.all(p) {
			x := rl{CatRole{P: c.Mainsnak.item()}, 1000 + i}
			if x.P == 0 || seen[x.P] {
				continue
			}
			seen[x.P] = true
			for _, s := range c.Qualifiers["P453"] {
				if x.R = s.item(); x.R != 0 {
					break
				}
			}
			for _, s := range c.Qualifiers["P1545"] {
				if n, err := strconv.Atoi(s.str()); err == nil {
					x.n = n
				}
			}
			if p == "P725" {
				x.n += 5000
			}
			cast = append(cast, x)
		}
	}
	sort.SliceStable(cast, func(i, j int) bool { return cast[i].n < cast[j].n })
	f.Cast = nil
	for i := 0; i < len(cast) && i < 30; i++ {
		f.Cast = append(f.Cast, cast[i].CatRole)
	}
}

// texts берёт вступления статей: по 20 за запрос
func (b *catBuilder) texts(arts []string, max int, each func(art, text string)) error {
	got, cont, from := map[string]string{}, map[string]string{}, map[string]string{}
	for {
		q := url.Values{"action": {"query"}, "prop": {"extracts"}, "exintro": {"1"}, "explaintext": {"1"}, "exlimit": {"20"}, "titles": {strings.Join(arts, "|")}, "redirects": {"1"}}
		for k, v := range cont {
			q.Set(k, v)
		}
		var r struct {
			Continue map[string]string
			Query    struct {
				Normalized, Redirects []struct{ From, To string }
				Pages                 []struct{ Title, Extract string }
			}
		}
		if err := b.post(b.wiki, q, &r); err != nil {
			return err
		}
		for _, x := range append(r.Query.Normalized, r.Query.Redirects...) {
			from[x.From] = x.To
		}
		for _, p := range r.Query.Pages {
			if p.Extract != "" {
				got[p.Title] = p.Extract
			}
		}
		if len(r.Continue) == 0 {
			break
		}
		cont = r.Continue
	}
	for _, a := range arts {
		t := a
		for i := 0; i < 3 && from[t] != ""; i++ {
			t = from[t]
		}
		each(a, cutText(got[t], max))
	}
	return nil
}

// cutText обрезает по концу абзаца или предложения
func cutText(s string, max int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	s = string(r[:max])
	for _, e := range []string{"\n", ". "} {
		if i := strings.LastIndex(s, e); i > len(s)/2 {
			return strings.TrimSpace(s[:i+1])
		}
	}
	return s + "…"
}

// part делит работу на порции и останавливается, когда вышло время
func part[T any](what string, l []T, n int, till time.Time, f func([]T) error) error {
	logf("%s: %d", what, len(l))
	for i := 0; i < len(l); i += n {
		if time.Now().After(till) {
			logf("%s: время вышло, осталось %d — в следующий раз", what, len(l)-i)
			return nil
		}
		e := i + n
		if e > len(l) {
			e = len(l)
		}
		if err := f(l[i:e]); err != nil {
			return fmt.Errorf("%s: %v", what, err)
		}
		if i/n%200 == 199 {
			logf("%s: %d из %d", what, e, len(l))
		}
	}
	return nil
}

func (b *catBuilder) build(limit time.Duration) error {
	start := time.Now()
	till := func(k float64) time.Time { return start.Add(time.Duration(float64(limit) * k)) }
	if err := b.list(); err != nil {
		return fmt.Errorf("%w: %v", errList, err)
	}
	// Сначала новые, потом самые давние
	var l []*CatFilm
	for _, f := range b.films {
		l = append(l, f)
	}
	sort.Slice(l, func(i, j int) bool {
		if l[i].Upd != l[j].Upd {
			return l[i].Upd < l[j].Upd
		}
		return l[i].Q < l[j].Q
	})
	var todo []*CatFilm
	old := 0
	for _, f := range l {
		if f.Upd == 0 {
			todo = append(todo, f)
		} else if b.today-f.Upd > 30 && old < b.refresh {
			old++
			f.TUpd = 0
			todo = append(todo, f)
		}
	}
	if err := part("Подробности", todo, 50, till(.35), func(p []*CatFilm) error {
		var ids []int32
		for _, f := range p {
			ids = append(ids, f.Q)
		}
		return b.entities(ids, "labels|claims|sitelinks", func(id int32, e *wbEntity) { b.fillFilm(b.films[id], e) })
	}); err != nil {
		return err
	}
	byArt := map[string]*CatFilm{}
	var arts []string
	sort.Slice(l, func(i, j int) bool { return l[i].Pop > l[j].Pop })
	for _, f := range l {
		if f.TUpd == 0 {
			byArt[f.Art] = f
			arts = append(arts, f.Art)
		}
	}
	if err := part("Описания", arts, 20, till(.6), func(p []string) error {
		return b.texts(p, 2500, func(a, t string) {
			f := byArt[a]
			if f.TUpd = b.today; t != "" {
				f.Text = t
			}
		})
	}); err != nil {
		return err
	}
	// Люди: сначала из самых известных фильмов
	need, ids := map[int32]bool{}, []int32{}
	add := func(p int32) {
		if !need[p] {
			need[p] = true
			if b.people[p] == nil {
				ids = append(ids, p)
			}
		}
	}
	for _, f := range l {
		for _, p := range f.Dir {
			add(p)
		}
		for _, c := range f.Cast {
			add(c.P)
		}
		for _, p := range f.Wr {
			add(p)
		}
	}
	for p := range b.people {
		if !need[p] {
			delete(b.people, p)
		}
	}
	if err := part("Люди", ids, 50, till(.8), func(p []int32) error {
		return b.entities(p, "labels|claims|sitelinks", func(id int32, e *wbEntity) {
			x := &CatPerson{Q: id, Name: e.label(), Art: e.Sitelinks["ruwiki"].Title, Birth: e.date("P569"), Death: e.date("P570"), Img: e.first("P18")}
			if pl := e.items("P19", 1); len(pl) > 0 {
				x.Place = pl[0]
			}
			if x.Name == "" && x.Art != "" {
				x.Name = cleanArt(x.Art)
			}
			if x.Name != "" {
				b.people[id] = x
			}
		})
	}); err != nil {
		return err
	}
	arts = nil
	bio := map[string]*CatPerson{}
	done := map[int32]bool{}
	for _, f := range l {
		for _, c := range append(append([]CatRole{}, f.Cast...), roles(f.Dir)...) {
			if p := b.people[c.P]; p != nil && p.Art != "" && p.TUpd == 0 && !done[p.Q] {
				done[p.Q] = true
				bio[p.Art] = p
				arts = append(arts, p.Art)
			}
		}
	}
	if err := part("Биографии", arts, 20, till(.93), func(p []string) error {
		return b.texts(p, 1800, func(a, t string) { bio[a].Text, bio[a].TUpd = t, b.today })
	}); err != nil {
		return err
	}
	// Названия жанров, стран, мест и ролей
	ids = nil
	lab := map[int32]bool{}
	name := func(l ...int32) {
		for _, x := range l {
			if x != 0 && !lab[x] {
				lab[x] = true
				if _, ok := b.labels[x]; !ok {
					ids = append(ids, x)
				}
			}
		}
	}
	for _, f := range l {
		name(f.Genre...)
		name(f.Land...)
	}
	for _, f := range l {
		for _, c := range f.Cast {
			name(c.R)
		}
	}
	for _, p := range b.people {
		name(p.Place)
	}
	return part("Названия", ids, 50, till(1), func(p []int32) error {
		return b.entities(p, "labels", func(id int32, e *wbEntity) { b.labels[id] = e.label() })
	})
}

func roles(l []int32) []CatRole {
	var o []CatRole
	for _, x := range l {
		o = append(o, CatRole{P: x})
	}
	return o
}

func (b *catBuilder) load(path string) error {
	return readCatalog(path, func(l *catLine) error {
		switch {
		case l.F != nil:
			b.films[l.F.Q] = l.F
		case l.P != nil:
			b.people[l.P.Q] = l.P
		}
		for k, v := range l.L {
			b.labels[k] = v
		}
		return nil
	})
}

func (b *catBuilder) save(path string) (catHead, error) {
	h := catHead{Format: 1, Built: time.Now().Unix(), Films: len(b.films), People: len(b.people)}
	for _, f := range b.films {
		if f.Upd == 0 || f.TUpd == 0 {
			h.Waiting++
		}
	}
	f, err := os.Create(path + ".tmp")
	if err != nil {
		return h, err
	}
	z, _ := gzip.NewWriterLevel(f, gzip.BestCompression)
	w := bufio.NewWriterSize(z, 1<<20)
	e := json.NewEncoder(w)
	e.SetEscapeHTML(false)
	put := func(l catLine) {
		if err == nil {
			err = e.Encode(l)
		}
	}
	put(catLine{H: &h})
	m, keys := map[int32]string{}, []int{}
	for k := range b.labels {
		keys = append(keys, int(k))
	}
	sort.Ints(keys)
	for _, k := range keys {
		if m[int32(k)] = b.labels[int32(k)]; len(m) == 1000 {
			put(catLine{L: m})
			m = map[int32]string{}
		}
	}
	if len(m) > 0 {
		put(catLine{L: m})
	}
	keys = keys[:0]
	for k := range b.films {
		keys = append(keys, int(k))
	}
	sort.Ints(keys)
	for _, k := range keys {
		put(catLine{F: b.films[int32(k)]})
	}
	keys = keys[:0]
	for k := range b.people {
		keys = append(keys, int(k))
	}
	sort.Ints(keys)
	for _, k := range keys {
		put(catLine{P: b.people[int32(k)]})
	}
	for _, c := range []func() error{w.Flush, z.Close, f.Close} {
		if x := c(); err == nil {
			err = x
		}
	}
	if err == nil {
		err = os.Rename(path+".tmp", path)
	}
	return h, err
}

func fileSum(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

func newCatBuilder() *catBuilder {
	return &catBuilder{wiki: "https://ru.wikipedia.org/w/api.php", data: "https://www.wikidata.org/w/api.php", c: http.Client{Timeout: 3 * time.Minute},
		pause: 450 * time.Millisecond, // не больше 133 запросов в минуту при разрешённых 200
		films: map[int32]*CatFilm{}, people: map[int32]*CatPerson{}, labels: map[int32]string{}, today: int32(time.Now().Unix() / 86400), refresh: 4000}
}

// buildCatalog — запуск с ключом -build-catalog: файл каталога и рядом catalog.json с его суммой
func buildCatalog(path string, limit time.Duration) error {
	b := newCatBuilder()
	if exists(path) {
		if err := b.load(path); err != nil {
			return fmt.Errorf("прошлый каталог не читается: %v", err)
		}
		logf("Прошлый каталог: %d записей, людей %d", len(b.films), len(b.people))
	}
	if err := b.build(limit); err != nil {
		if len(b.films) == 0 || errors.Is(err, errList) {
			return err
		}
		// Сбой посреди работы: сохраняем собранное, следующий запуск продолжит с этого места
		fmt.Printf("::warning::Каталог собран не полностью: %v\n", err)
	}
	h, err := b.save(path)
	if err != nil {
		return err
	}
	sum, size, err := fileSum(path)
	if err != nil {
		return err
	}
	j, _ := json.Marshal(catInfo{h, sum, size})
	logf("Готово: записей %d, людей %d, без подробностей %d, файл %d МБ", h.Films, h.People, h.Waiting, size>>20)
	return os.WriteFile(strings.TrimSuffix(path, ".jsonl.gz")+".json", j, 0o644)
}
