package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Видео по ссылке: к записи каталога можно прикрепить прямую ссылку на видеофайл (MKV, MP4, M3U8…)
// или фильм с другого медиасервера, к которому есть вход. Файл не скачивается, а читается во время
// просмотра. Такая запись — обычный фильм базы, поэтому плеер, дорожки и история работают как всегда.
// Страницы сайтов не разбираются: нужна ссылка на сам файл или поток.

const linkLib = "links"

type Link struct {
	Cat         int32 // запись каталога
	Label       string
	Season, Ep  int
	URL         string // прямая ссылка
	Source      string // или медиасервер (Config.Sources) и номер фильма на нём
	Item, Media string
	Ext         string
	Hide        bool // не показывать в общем списке: серии и вторые озвучки видны в карточке каталога
}

// Source — другой медиасервер: Jellyfin, Emby или Aristocrat Media
type Source struct{ ID, Name, Base, Token, UID string }

var rxQuery = regexp.MustCompile(`(https?://)(?:[^\s/@"']+@)?([^\s?"']+)(\?[^\s"']*)?`)

// hideKeys убирает из текста пароли и ключи в адресах
func hideKeys(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	return rxQuery.ReplaceAllString(s, "$1$2")
}

func isURL(p string) bool {
	return strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://")
}

// input — что открывать: путь к файлу или адрес (под замком на чтение)
func (d *Data) input(m *Movie) string {
	l := m.Link
	if l == nil {
		return m.Path
	}
	if l.Source == "" {
		return l.URL
	}
	for _, s := range d.Config.Sources {
		if s.ID == l.Source {
			q := url.Values{"static": {"true"}, "api_key": {s.Token}}
			if l.Media != "" {
				q.Set("MediaSourceId", l.Media)
			}
			return s.Base + "/Videos/" + l.Item + "/stream?" + q.Encode()
		}
	}
	return "http://0.0.0.0/" // сервер удалили
}

func (a *App) input(m *Movie) string {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	return a.st.d.input(m)
}

func (m *Movie) ext() string {
	if m.Link != nil {
		return m.Link.Ext
	}
	return extOf(m.Path)
}

func extOf(p string) string {
	if isURL(p) {
		if u, err := url.Parse(p); err == nil {
			p = u.Path
		}
	}
	p = strings.ToLower(p)
	return path.Ext(p[strings.LastIndexAny(p, `/\`)+1:])
}

// ffIn — вход для ffmpeg и ffprobe. По сети разрешены только сетевые протоколы:
// подложенный плейлист не сможет прочитать файлы сервера.
func ffIn(p string) []string {
	if !isURL(p) {
		return []string{"-i", "file:" + p}
	}
	return []string{"-protocol_whitelist", "http,https,tcp,tls,crypto,httpproxy", "-user_agent", catAgent, "-rw_timeout", "30000000", "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "8", "-i", p}
}

var linkHTTP = &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: 40 * time.Second, MaxIdleConnsPerHost: 8, IdleConnTimeout: time.Minute}}

func linkGet(ctx context.Context, method, u, rng string) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, errors.New("неверный адрес")
	}
	r.Header.Set("User-Agent", catAgent)
	if rng != "" {
		r.Header.Set("Range", rng)
	}
	res, err := linkHTTP.Do(r)
	if err != nil {
		return nil, errors.New(hideKeys(err.Error()))
	}
	return res, nil
}

// remote отдаёт видео по ссылке через сервер: адрес и ключи зрителю не видны
func (a *App) remote(w http.ResponseWriter, r *http.Request, m *Movie, attach bool) {
	if m.ext() == ".m3u8" {
		http.Error(w, "это поток, он доступен только для просмотра", http.StatusNotFound)
		return
	}
	res, err := linkGet(r.Context(), r.Method, a.input(m), r.Header.Get("Range"))
	if err != nil {
		http.Error(w, "видео по ссылке не отвечает", http.StatusNotFound)
		return
	}
	defer res.Body.Close()
	if res.StatusCode != 200 && res.StatusCode != 206 && res.StatusCode != 416 {
		http.Error(w, "видео по ссылке недоступно", http.StatusNotFound)
		return
	}
	for _, h := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified"} {
		if v := res.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	t := mimes[m.ext()]
	if t == "" {
		t = "application/octet-stream"
	}
	w.Header().Set("Content-Type", t)
	if attach {
		mt := m.meta()
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(safeName(mt.Title)+m.ext()))
	}
	w.WriteHeader(res.StatusCode)
	a.direct.Add(1)
	defer a.direct.Add(-1)
	_, _ = io.Copy(w, res.Body)
}

// rangeFile читает удалённый файл кусками — для оглавления MKV и MP4
type rangeFile struct {
	u       string
	size    int64
	pos, at int64
	buf     []byte
	left    int // предел запросов: странный файл не должен качаться целиком
}

func openRange(u string) (*rangeFile, error) {
	f := &rangeFile{u: u, left: 60}
	if err := f.fill(0); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *rangeFile) fill(at int64) error {
	if f.left--; f.left < 0 {
		return errors.New("оглавление слишком большое")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := linkGet(ctx, "GET", f.u, fmt.Sprintf("bytes=%d-%d", at, at+1<<20-1))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 206 {
		return errors.New("сервер не поддерживает перемотку")
	}
	c := res.Header.Get("Content-Range")
	if f.size, err = strconv.ParseInt(c[strings.LastIndexByte(c, '/')+1:], 10, 64); err != nil {
		return errors.New("размер файла неизвестен")
	}
	f.at = at
	f.buf, err = io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return err
}

func (f *rangeFile) Read(b []byte) (int, error) {
	if f.pos >= f.size {
		return 0, io.EOF
	}
	if f.pos < f.at || f.pos >= f.at+int64(len(f.buf)) {
		if err := f.fill(f.pos); err != nil {
			return 0, err
		}
		if len(f.buf) == 0 {
			return 0, io.ErrUnexpectedEOF
		}
	}
	n := copy(b, f.buf[f.pos-f.at:])
	f.pos += int64(n)
	return n, nil
}

func (f *rangeFile) Seek(o int64, wh int) (int64, error) {
	switch wh {
	case io.SeekCurrent:
		o += f.pos
	case io.SeekEnd:
		o += f.size
	}
	if o < 0 {
		return 0, errors.New("неверная перемотка")
	}
	f.pos = o
	return o, nil
}

var errPage = errors.New("Это страница сайта, а не видео. Нужна прямая ссылка на файл или поток (MKV, MP4, M3U8), страница фильма на вашем медиасервере или на archive.org")

// checkLink: по ссылке должно быть видео, а не страница сайта
func checkLink(u string) (string, error) {
	x, err := url.Parse(u)
	if err != nil || x.Host == "" || x.Scheme != "http" && x.Scheme != "https" {
		return "", errors.New("Нужна ссылка, которая начинается с http:// или https://")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	res, err := linkGet(ctx, "GET", u, "bytes=0-1023")
	if err != nil {
		return "", fmt.Errorf("Ссылка не открывается с сервера: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 && res.StatusCode != 206 {
		return "", fmt.Errorf("По ссылке ответ %d: видео недоступно", res.StatusCode)
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
	ct := strings.ToLower(res.Header.Get("Content-Type"))
	if strings.HasPrefix(strings.TrimSpace(string(b)), "#EXTM3U") || strings.Contains(ct, "mpegurl") {
		return ".m3u8", nil
	}
	if strings.Contains(ct, "text/html") || strings.HasPrefix(http.DetectContentType(b), "text/") {
		return "", errPage
	}
	switch {
	case len(b) > 4 && string(b[:4]) == "\x1a\x45\xdf\xa3":
		return ".mkv", nil
	case len(b) > 8 && string(b[4:8]) == "ftyp":
		return ".mp4", nil
	}
	return extOf(u), nil
}

// ---------- Другие медиасерверы ----------

type srcItem struct {
	Id, Name, Type, SeriesName, Container string
	ProductionYear                        int
	IndexNumber, ParentIndexNumber        int
	MediaSources                          []struct{ Id, Name, Container string }
}

func (s *Source) jf() *jf {
	return &jf{base: s.Base, token: s.Token, uid: s.UID, hc: &http.Client{Timeout: 25 * time.Second}}
}

func (a *App) sources() []Source {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	return append([]Source{}, a.st.d.Config.Sources...)
}

var rxItem = regexp.MustCompile(`(?i)(?:[?&]id=|/film/|/items/)([0-9a-f-]{32,36}|\d+)`)

// parsePage узнаёт страницу фильма на добавленном медиасервере
func parsePage(u string, l []Source) (*Source, string) {
	for i := range l {
		if s := &l[i]; strings.HasPrefix(strings.ToLower(u), strings.ToLower(s.Base)+"/") {
			if m := rxItem.FindStringSubmatch(u[len(s.Base):]); m != nil {
				return s, strings.ReplaceAll(m[1], "-", "")
			}
		}
	}
	return nil, ""
}

// fromSource превращает фильм или сериал другого сервера в ссылки
func fromSource(s *Source, id string) ([]Link, error) {
	j := s.jf()
	var it srcItem
	if err := j.do("GET", "/Users/"+s.UID+"/Items/"+id+"?Fields=MediaSources", nil, &it); err != nil {
		return nil, srcErr(s, err)
	}
	list := []srcItem{it}
	if it.Type == "Series" || it.Type == "Season" {
		var r struct{ Items []srcItem }
		if err := j.do("GET", "/Users/"+s.UID+"/Items?Recursive=true&IncludeItemTypes=Episode&Fields=MediaSources&SortBy=ParentIndexNumber,IndexNumber&Limit=3000&ParentId="+id, nil, &r); err != nil {
			return nil, srcErr(s, err)
		}
		list = r.Items
	}
	var o []Link
	for _, x := range list {
		if x.Type != "Movie" && x.Type != "Episode" && x.Type != "Video" {
			continue
		}
		l := Link{Source: s.ID, Item: x.Id, Label: s.Name}
		if x.Type == "Episode" {
			l.Season, l.Ep = x.ParentIndexNumber, x.IndexNumber
		}
		ms := x.MediaSources
		if len(ms) == 0 {
			ms = append(ms, struct{ Id, Name, Container string }{Container: x.Container})
		}
		for _, v := range ms {
			y := l
			y.Media = v.Id
			if y.Ext = ".mkv"; v.Container != "" {
				y.Ext = "." + strings.ToLower(strings.Split(v.Container, ",")[0])
				if v.Container == "mov,mp4,m4a,3gp,3g2,mj2" {
					y.Ext = ".mp4"
				}
			}
			if len(ms) > 1 && v.Name != "" { // несколько версий: разные озвучки или качество
				y.Label = v.Name
			}
			o = append(o, y)
		}
	}
	if len(o) == 0 {
		return nil, errors.New("На этой странице сервера «" + s.Name + "» нет видео")
	}
	return o, nil
}

func srcErr(s *Source, err error) error {
	return fmt.Errorf("Сервер «%s»: %s", s.Name, strings.ReplaceAll(hideKeys(err.Error()), "старый сервер ", ""))
}

// ---------- Привязка к каталогу ----------

func same(a, b *Link) bool {
	return a.Cat == b.Cat && a.URL == b.URL && a.Source == b.Source && a.Item == b.Item && a.Media == b.Media
}

// catMeta — описание для базы из записи каталога
func (a *App) catMeta(d *catData, f *catItem) Meta {
	mt := Meta{Title: f.Title, OrigTitle: f.Orig, Plot: d.read(f.text), Year: int(f.year), Genres: f.genres, Countries: f.lands, Runtime: int(f.Min), IDs: map[string]string{}}
	if len(f.Date) == 10 {
		mt.Premiered = f.Date
	}
	if f.Imdb != "" {
		mt.IDs["Imdb"] = f.Imdb
	}
	who := func(p int32, role, typ string) {
		if h := d.people[p]; h != nil {
			mt.People = append(mt.People, Actor{h.Name, role, typ})
		}
	}
	for _, p := range f.Dir {
		who(p, "", "Director")
	}
	for _, c := range f.Cast {
		who(c.P, d.labels[c.R], "Actor")
	}
	return mt
}

// addLinks создаёт фильмы базы для ссылок. cat меньше нуля — фильма нет в каталоге
func (a *App) addLinks(cat int32, mt Meta, l []Link) int {
	n := 0
	a.st.change(true, func(b *Data) {
		has := false
		var have []*Link
		for _, m := range b.Movies {
			if m.Link != nil && m.Link.Cat == cat {
				have = append(have, m.Link)
				has = has || !m.Link.Hide
			}
		}
	next:
		for i := range l {
			x := l[i]
			x.Cat = cat
			for _, h := range have {
				if same(h, &x) {
					continue next
				}
			}
			y := mt
			if x.Season > 0 || x.Ep > 0 {
				y.Title = fmt.Sprintf("%s. Сезон %d, серия %d", mt.Title, x.Season, x.Ep)
				y.Runtime = 0
			}
			x.Hide = has
			has = true
			id := hashID("link:" + newID())
			b.Movies[id] = &Movie{ID: id, LibID: linkLib, Path: linkLib + ":" + id, Added: time.Now(), Link: &x, Imported: &y}
			have = append(have, &x)
			n++
		}
	})
	return n
}

func (a *App) dropLink(id string) {
	a.st.change(true, func(b *Data) {
		m := b.Movies[id]
		if m == nil || m.Link == nil {
			return
		}
		delete(b.Movies, id)
		for _, u := range b.UD {
			delete(u, id)
		}
		if m.Link.Hide {
			return
		}
		var first *Movie // в общем списке остаётся следующая ссылка этого фильма
		for _, x := range b.Movies {
			if x.Link != nil && x.Link.Cat == m.Link.Cat && (first == nil || linkLess(x, first)) {
				first = x
			}
		}
		if first != nil {
			l := *first.Link
			l.Hide = false
			first.Link = &l
		}
	})
	_ = os.Remove(a.st.dir + "/index/" + id + ".json")
}

func (a *App) group(m *Movie) []string {
	if m.Link.Cat > 0 {
		return []string{m.ID}
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	var o []string
	for id, x := range a.st.d.Movies {
		if x.Link != nil && x.Link.Cat == m.Link.Cat {
			o = append(o, id)
		}
	}
	return o
}

func linkLess(a, b *Movie) bool {
	x, y := a.Link, b.Link
	if x.Season != y.Season {
		return x.Season < y.Season
	}
	if x.Ep != y.Ep {
		return x.Ep < y.Ep
	}
	if !a.Added.Equal(b.Added) {
		return a.Added.Before(b.Added)
	}
	return a.ID < b.ID
}

// videos — всё, что можно посмотреть для записи каталога
func (a *App) videos(f *catItem, u *User) []M {
	own := a.owned(u)
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	o := []M{}
	put := func(m *Movie, label string) M {
		var au []string
		if m.Probe != nil {
			for i, s := range m.Probe.audios(-1) {
				au = append(au, audioLabel(s, i))
			}
		}
		ud := a.st.d.UD[u.ID][m.ID]
		x := M{"MovieId": m.ID, "Label": label, "Audio": nn(au), "Played": ud.Played, "Started": ud.Pos > 0, "Error": ""}
		if m.Probe == nil {
			x["Error"] = m.ProbeErr
		}
		return x
	}
	if id := f.file(own); id != "" {
		if m := a.st.d.Movies[id]; m != nil {
			o = append(o, put(m, "Файл на сервере"))
		}
	}
	var l []*Movie
	for _, m := range a.st.d.Movies {
		if m.Link != nil && m.Link.Cat == f.Q {
			l = append(l, m)
		}
	}
	sort.Slice(l, func(i, j int) bool { return linkLess(l[i], l[j]) })
	for _, m := range l {
		x := put(m, m.Link.Label)
		x["Link"], x["Season"], x["Episode"] = true, m.Link.Season, m.Link.Ep
		o = append(o, x)
	}
	return o
}

// linkAPI — правка карточки каталога: ссылки (администратор) и постер (кто может править)
func (a *App) linkAPI(w http.ResponseWriter, r *http.Request, d *catData, f *catItem, op, id string, u *User) {
	bad := func(t string) { http.Error(w, t, 400) }
	if op == "poster" {
		if !u.canEdit() {
			http.Error(w, "нет права на редактирование", 403)
			return
		}
		var im Img
		if r.Method == "POST" {
			b, err := readUpload(r.Body)
			if err == nil {
				im, err = a.saveImage("images", "cat-"+strconv.Itoa(int(f.Q)), b)
			}
			if err != nil {
				bad(err.Error())
				return
			}
		}
		a.st.change(false, func(b *Data) {
			if b.Posters == nil {
				b.Posters = map[int32]Img{}
			}
			if delete(b.Posters, f.Q); r.Method == "POST" {
				b.Posters[f.Q] = im
			}
		})
		_ = a.st.save()
		w.WriteHeader(204)
		return
	}
	if !u.Admin {
		http.Error(w, "нужны права администратора", 403)
		return
	}
	src := a.sources()
	switch {
	case op == "find" && r.Method == "GET":
		out, fails := []M{}, []string{}
		for i := range src {
			s := &src[i]
			var x struct{ Items []srcItem }
			if err := s.jf().do("GET", "/Users/"+s.UID+"/Items?Recursive=true&IncludeItemTypes=Movie,Series&Limit=12&SearchTerm="+url.QueryEscape(f.Title), nil, &x); err != nil {
				fails = append(fails, srcErr(s, err).Error())
				continue
			}
			for _, y := range x.Items {
				out = append(out, M{"Source": s.ID, "Server": s.Name, "Item": y.Id, "Name": y.Name, "Year": y.ProductionYear, "Series": y.Type == "Series"})
			}
		}
		writeJSON(w, M{"Items": out, "Errors": fails, "Sources": len(src)})
	case op == "link" && r.Method == "DELETE":
		if m, ok := a.snap(id); !ok || m.Link == nil || m.Link.Cat != f.Q {
			http.NotFound(w, r)
			return
		}
		a.dropLink(id)
		_ = a.st.save()
		w.WriteHeader(204)
	case op == "link" && r.Method == "POST":
		var b struct {
			URL, Label, Source, Item string
			Season, Episode          int
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b) != nil || b.Season < 0 || b.Episode < 0 || len([]rune(b.Label)) > 100 {
			bad("Проверьте, что вписано")
			return
		}
		b.URL, b.Label = strings.TrimSpace(b.URL), strings.TrimSpace(b.Label)
		var l []Link
		var err error
		var s *Source
		if b.Source != "" {
			for i := range src {
				if src[i].ID == b.Source {
					s = &src[i]
				}
			}
			if s == nil {
				bad("Этот медиасервер удалён")
				return
			}
		} else {
			s, b.Item = parsePage(b.URL, src)
		}
		if s != nil {
			if l, err = fromSource(s, b.Item); err == nil && len(l) == 1 {
				if b.Label != "" {
					l[0].Label = b.Label
				}
				if l[0].Ep == 0 {
					l[0].Season, l[0].Ep = b.Season, b.Episode
				}
			}
		} else if x, e := url.Parse(b.URL); e == nil && archiveID(x) != "" {
			_, l, err = archiveCard(archiveID(x))
		} else {
			var ext string
			if ext, err = checkLink(b.URL); err == nil {
				if b.Label == "" {
					b.Label = "По ссылке"
				}
				l = []Link{{URL: b.URL, Label: b.Label, Season: b.Season, Ep: b.Episode, Ext: ext}}
			}
		}
		if err != nil {
			bad(err.Error())
			return
		}
		n := a.addLinks(f.Q, a.catMeta(d, f), l)
		if n == 0 {
			bad("Это видео уже добавлено")
			return
		}
		_ = a.st.save()
		a.sc.start(false) // длительность и дорожки прочитаются в фоне
		logf("К «%s» добавлено видео по ссылке: %d", f.Title, n)
		writeJSON(w, M{"Added": n})
	default:
		http.NotFound(w, r)
	}
}

// sourceAPI — список других медиасерверов (администратор)
func (a *App) sourceAPI(w http.ResponseWriter, r *http.Request, id string) {
	switch r.Method {
	case "GET":
		o := []M{}
		for _, s := range a.sources() {
			o = append(o, M{"ID": s.ID, "Name": s.Name, "Base": s.Base})
		}
		writeJSON(w, o)
	case "POST":
		var b struct{ Name, Base, User, Pass string }
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b) != nil {
			http.Error(w, "bad json", 400)
			return
		}
		j := newJF(b.Base)
		for _, cut := range []string{"/web", "/#", "?"} { // вставили адрес страницы, а не сервера
			if i := strings.Index(j.base, cut); i > 0 {
				j.base = strings.TrimRight(j.base[:i], "/")
			}
		}
		if x, err := url.Parse(j.base); err != nil || x.Host == "" || x.Scheme != "http" && x.Scheme != "https" {
			http.Error(w, "Нужен адрес сервера, например http://192.168.0.10:8096", 400)
			return
		}
		j.hc = &http.Client{Timeout: 25 * time.Second}
		if err := j.login(strings.TrimSpace(b.User), b.Pass); err != nil {
			http.Error(w, strings.ReplaceAll(hideKeys(err.Error()), "старый сервер", "сервер"), 400)
			return
		}
		s := Source{ID: newID()[:12], Name: strings.TrimSpace(b.Name), Base: j.base, Token: j.token, UID: j.uid}
		if s.Name == "" {
			s.Name = strings.SplitN(j.base, "://", 2)[1]
		}
		a.st.change(false, func(d *Data) {
			l := append([]Source{}, d.Config.Sources...)
			for i := range l {
				if l[i].Base == s.Base { // повторный вход: прикреплённые фильмы остаются
					s.ID = l[i].ID
					l[i] = s
					d.Config.Sources = l
					return
				}
			}
			d.Config.Sources = append(l, s)
		})
		_ = a.st.save()
		w.WriteHeader(204)
	case "DELETE":
		a.st.change(true, func(d *Data) {
			var l []Source
			for _, s := range d.Config.Sources {
				if s.ID != id {
					l = append(l, s)
				}
			}
			d.Config.Sources = l
		})
		a.st.mu.RLock()
		var gone []string
		for k, m := range a.st.d.Movies {
			if m.Link != nil && m.Link.Source == id && id != "" {
				gone = append(gone, k)
			}
		}
		a.st.mu.RUnlock()
		for _, k := range gone {
			a.dropLink(k)
		}
		_ = a.st.save()
		w.WriteHeader(204)
	default:
		http.NotFound(w, r)
	}
}
