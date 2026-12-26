package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Релиз по ссылке: администратор вставляет адрес страницы, сервер берёт карточку и видео.
//   - страница своего медиасервера — карточка и видео, у сериала сразу все серии;
//   - страница Internet Archive — карточка и видео из открытого доступа;
//   - любая другая страница — только карточка и постер, видео указывают прямой ссылкой;
//   - прямая ссылка на файл или поток — видео.

type card struct {
	Meta   Meta
	Poster string
	Kind   string // server, archive, page, file
	Note   string
}

var archiveBase = "https://archive.org"

func (a *App) release(u, video string) (card, []Link, error) {
	u, video = strings.TrimSpace(u), strings.TrimSpace(video)
	src := a.sources()
	var c card
	var l []Link
	x, err := url.Parse(u)
	if err != nil || x.Host == "" || x.Scheme != "http" && x.Scheme != "https" {
		return c, nil, errors.New("Нужна ссылка, которая начинается с http:// или https://")
	}
	if s, id := parsePage(u, src); s != nil {
		c, l, err = serverCard(s, id)
	} else if id := archiveID(x); id != "" {
		c, l, err = archiveCard(id)
	} else if h := strings.TrimPrefix(x.Hostname(), "www."); h == "kinopoisk.ru" || strings.HasSuffix(h, ".kinopoisk.ru") {
		return c, nil, errors.New("Кинопоиск запрещает программам копировать свои карточки и постеры. Найдите фильм в каталоге, оттуда есть кнопка на его страницу")
	} else if ext, e := checkLink(u); e == nil {
		c.Kind = "file"
		c.Meta.Title, c.Meta.Year = titleFromPath(x.Path)
		l = []Link{{URL: u, Label: "По ссылке", Ext: ext}}
	} else if errors.Is(e, errPage) {
		c, err = pageCard(u)
	} else {
		err = e
	}
	if err == nil && video != "" {
		var ext string
		if ext, err = checkLink(video); err == nil {
			l = append(l, Link{URL: video, Label: "По ссылке", Ext: ext})
		}
	}
	return c, l, err
}

func getText(u string, max int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	res, err := linkGet(ctx, "GET", u, "")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("страница ответила %d", res.StatusCode)
	}
	return io.ReadAll(io.LimitReader(res.Body, max))
}

func serverCard(s *Source, id string) (card, []Link, error) {
	var it jfItem
	c := card{Kind: "server"}
	if err := s.jf().do("GET", "/Users/"+s.UID+"/Items/"+id, nil, &it); err != nil {
		return c, nil, srcErr(s, err)
	}
	l, err := fromSource(s, id)
	if err != nil {
		return c, nil, err
	}
	c.Meta = Meta{Title: it.Name, OrigTitle: it.OriginalTitle, Plot: it.Overview, Year: it.ProductionYear, Premiered: day(it.PremiereDate), Rating: it.CommunityRating, Genres: it.Genres, Countries: it.ProductionLocations, People: it.People, IDs: it.ProviderIds}
	if t := it.ImageTags["Primary"]; t != "" {
		c.Poster = s.Base + "/Items/" + id + "/Images/Primary?maxHeight=1200&tag=" + url.QueryEscape(t)
	}
	return c, l, nil
}

// ---------- Internet Archive ----------

func archiveID(u *url.URL) string {
	b, _ := url.Parse(archiveBase)
	if h := strings.TrimPrefix(u.Host, "www."); h != b.Host {
		return ""
	}
	if p := strings.Split(strings.Trim(u.Path, "/"), "/"); len(p) > 1 && (p[0] == "details" || p[0] == "download" && len(p) == 2) {
		return p[1]
	}
	return ""
}

// flex — поле, которое бывает строкой или списком
type flex string

func (f *flex) UnmarshalJSON(b []byte) error {
	var s string
	var l []string
	if json.Unmarshal(b, &s) == nil {
		*f = flex(s)
	} else if json.Unmarshal(b, &l) == nil {
		*f = flex(strings.Join(l, "\n"))
	}
	return nil
}

var rxCopy = regexp.MustCompile(`(?i)(\.ia|_512kb|_edit)$`)

func archiveCard(id string) (card, []Link, error) {
	c := card{Kind: "archive"}
	b, err := getText(archiveBase+"/metadata/"+url.PathEscape(id), 32<<20)
	if err != nil {
		return c, nil, fmt.Errorf("Internet Archive: %v", err)
	}
	var r struct {
		Metadata struct {
			Title, Description, Year, Date, Director, Creator, Mediatype flex
			Restricted                                                   flex `json:"access-restricted-item"`
		}
		Files []struct {
			Name, Source, Size string
			Private            flex
		}
	}
	if err := json.Unmarshal(b, &r); err != nil || r.Metadata.Title == "" {
		return c, nil, errors.New("Internet Archive: такой страницы нет")
	}
	if r.Metadata.Restricted == "true" {
		return c, nil, errors.New("Internet Archive: это видео закрыто для просмотра")
	}
	m := &c.Meta
	m.Title, m.Year = titleFromPath(string(r.Metadata.Title) + ".x")
	m.Plot = plain(string(r.Metadata.Description))
	for _, d := range []flex{r.Metadata.Year, r.Metadata.Date} {
		if m.Year == 0 && len(d) >= 4 {
			m.Year = atoi(string(d[:4]))
		}
	}
	if r.Metadata.Director != "" {
		m.People = []Actor{{string(r.Metadata.Director), "", "Director"}}
	}
	c.Poster = archiveBase + "/services/img/" + url.PathEscape(id)
	// У одного видео на архиве несколько копий: берём MP4 покрупнее, его проще всего показывать
	type file struct {
		name, ext string
		rank      int64
	}
	best := map[string]file{}
	for _, f := range r.Files {
		e := extOf(f.Name)
		if !isVideo(strings.ToLower(f.Name)) || f.Private == "true" {
			continue
		}
		n, _ := strconv.ParseInt(f.Size, 10, 64)
		if e == ".mp4" || e == ".m4v" {
			n += 1 << 50
		} else if e == ".mkv" {
			n += 1 << 49
		}
		k := strings.ToLower(rxCopy.ReplaceAllString(f.Name[:len(f.Name)-len(e)], ""))
		if o, ok := best[k]; !ok || n > o.rank {
			best[k] = file{f.Name, e, n}
		}
	}
	var keys []string
	for k := range best {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return naturalCmp(keys[i], keys[j]) < 0 })
	var l []Link
	for i, k := range keys {
		f := best[k]
		var p []string
		for _, s := range strings.Split(f.name, "/") {
			p = append(p, url.PathEscape(s))
		}
		x := Link{URL: archiveBase + "/download/" + url.PathEscape(id) + "/" + strings.Join(p, "/"), Label: "Internet Archive", Ext: f.ext}
		if len(keys) > 1 {
			x.Season, x.Ep, x.Label = 1, i+1, stem(baseName(f.name))
		}
		l = append(l, x)
	}
	if len(l) == 0 {
		return c, nil, errors.New("Internet Archive: на этой странице нет открытого видео")
	}
	if len(l) > 1 {
		c.Note = "На странице несколько видео. Они добавятся по порядку, как серии."
	}
	return c, l, nil
}

// ---------- Обычная страница: только карточка ----------

var (
	rxMeta     = regexp.MustCompile(`(?is)<meta\s[^>]*>`)
	rxAttr     = regexp.MustCompile(`(?is)([a-z:-]+)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	rxLD       = regexp.MustCompile(`(?is)<script[^>]*application/ld\+json[^>]*>(.*?)</script>`)
	rxTag      = regexp.MustCompile(`(?s)<[^>]*>`)
	rxTitle    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	rxBreak    = regexp.MustCompile(`(?i)<br\s*/?>|</p>|</div>`)
	rxPageYear = regexp.MustCompile(`\b(19\d\d|20\d\d)\b`)
	ldMovies   = []string{"Movie", "TVSeries", "TVMiniSeries", "VideoObject"}
)

func plain(s string) string {
	s = html.UnescapeString(rxTag.ReplaceAllString(rxBreak.ReplaceAllString(s, "\n"), ""))
	var o []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			o = append(o, l)
		}
	}
	return cutText(strings.Join(o, "\n"), 4000)
}

// ldText достаёт текст из значения: строка, объект с name/url или список таких
func ldText(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{html.UnescapeString(x)}
	case []any:
		var o []string
		for _, y := range x {
			o = append(o, ldText(y)...)
		}
		return o
	case M:
		for _, k := range []string{"name", "url", "contentUrl"} {
			if s, ok := x[k].(string); ok && s != "" {
				return []string{html.UnescapeString(s)}
			}
		}
	}
	return nil
}

func ldFind(v any) M {
	switch x := v.(type) {
	case []any:
		for _, y := range x {
			if m := ldFind(y); m != nil {
				return m
			}
		}
	case M:
		for _, t := range ldText(x["@type"]) {
			if contains(ldMovies, t) {
				return x
			}
		}
		return ldFind(x["@graph"])
	}
	return nil
}

func pageCard(u string) (card, error) {
	c := card{Kind: "page", Note: "С этой страницы берётся только карточка. Для видео впишите прямую ссылку на файл или поток."}
	b, err := getText(u, 4<<20)
	if err != nil {
		return c, fmt.Errorf("Страница не открывается: %v", err)
	}
	s := decodeText(b)
	og := map[string]string{}
	for _, t := range rxMeta.FindAllString(s, -1) {
		k, v := "", ""
		for _, a := range rxAttr.FindAllStringSubmatch(t, -1) {
			switch strings.ToLower(a[1]) {
			case "property", "name":
				k = strings.ToLower(a[2] + a[3])
			case "content":
				v = html.UnescapeString(a[2] + a[3])
			}
		}
		if og[k] == "" {
			og[k] = strings.TrimSpace(v)
		}
	}
	m := &c.Meta
	for _, t := range rxLD.FindAllStringSubmatch(s, -1) {
		var v any
		if json.Unmarshal([]byte(strings.TrimSpace(t[1])), &v) != nil {
			continue
		}
		x := ldFind(v)
		if x == nil {
			continue
		}
		one := func(k string) string {
			if l := ldText(x[k]); len(l) > 0 {
				return l[0]
			}
			return ""
		}
		m.Title, m.OrigTitle, m.Plot, c.Poster = one("name"), one("alternateName"), plain(one("description")), one("image")
		if d := one("datePublished") + one("dateCreated"); len(d) >= 4 {
			m.Year = atoi(d[:4])
		}
		m.Genres = ldText(x["genre"])
		for _, n := range ldText(x["director"]) {
			m.People = append(m.People, Actor{n, "", "Director"})
		}
		for _, n := range append(ldText(x["actor"]), ldText(x["actors"])...) {
			m.People = append(m.People, Actor{n, "", "Actor"})
		}
		break
	}
	if m.Title == "" {
		if m.Title = og["og:title"]; m.Title == "" {
			if t := rxTitle.FindStringSubmatch(s); t != nil {
				m.Title = plain(t[1])
			}
		}
		if y := rxPageYear.FindString(m.Title); y != "" && m.Year == 0 {
			m.Year = atoi(y)
			m.Title = strings.TrimRight(strings.SplitN(m.Title, y, 2)[0], " (,-–—")
		}
	}
	if m.Plot == "" {
		if m.Plot = plain(og["og:description"]); m.Plot == "" {
			m.Plot = plain(og["description"])
		}
	}
	if c.Poster == "" {
		c.Poster = og["og:image"]
	}
	if m.Title = strings.TrimSpace(m.Title); m.Title == "" {
		return c, errors.New("На странице не нашлось карточки фильма")
	}
	if base, err := url.Parse(u); err == nil && c.Poster != "" {
		if p, err := base.Parse(c.Poster); err == nil {
			c.Poster = p.String()
		}
	}
	return c, nil
}

// ---------- Добавление ----------

// similar ищет запись каталога для карточки
func (d *catData) similar(m *Meta) []*catItem {
	var sure, maybe []*catItem
	keys := []string{searchNorm(m.Title), searchNorm(m.OrigTitle)}
	for _, f := range d.films {
		hit := false
		for _, t := range strings.Split(f.key, "\n") {
			hit = hit || t != "" && (t == keys[0] || t == keys[1])
		}
		imdb := ""
		for k, v := range m.IDs {
			if strings.EqualFold(k, "imdb") {
				imdb = v
			}
		}
		n := int(f.year) - m.Year
		switch {
		case imdb != "" && f.Imdb == imdb:
			return []*catItem{f}
		case hit && m.Year > 0 && n >= -1 && n <= 1:
			sure = append(sure, f)
		case hit:
			maybe = append(maybe, f)
		}
	}
	if l := append(sure, maybe...); len(l) > 8 {
		return l[:8]
	} else {
		return l
	}
}

func (a *App) importAPI(w http.ResponseWriter, r *http.Request, d *catData, apply bool, u *User) {
	if !u.Admin {
		http.Error(w, "нужны права администратора", 403)
		return
	}
	var b struct {
		URL, Video, Title, Label string
		Film                     int32
		Year                     int
	}
	if r.Method != "POST" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b) != nil {
		http.Error(w, "bad json", 400)
		return
	}
	c, l, err := a.release(b.URL, b.Video)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if !apply {
		var m []M
		for _, f := range d.similar(&c.Meta) {
			m = append(m, f.dto(nil))
		}
		if m == nil {
			m = []M{}
		}
		who := []string{}
		for _, p := range c.Meta.People {
			if len(who) < 8 {
				who = append(who, p.Name)
			}
		}
		writeJSON(w, M{"Kind": c.Kind, "Note": c.Note, "Title": c.Meta.Title, "Year": c.Meta.Year, "Overview": c.Meta.Plot, "People": who, "Poster": c.Poster != "", "Videos": len(l), "Match": a.posters(m)})
		return
	}
	if len(l) == 1 && strings.TrimSpace(b.Label) != "" {
		l[0].Label = strings.TrimSpace(b.Label)
	}
	var f *catItem
	if i, ok := d.byQ[b.Film]; ok && b.Film != 0 {
		f = d.films[i]
	}
	if f == nil {
		if len(l) == 0 {
			http.Error(w, "Такого фильма в каталоге нет, а видео не указано. Впишите прямую ссылку на видео", 400)
			return
		}
		if t := strings.TrimSpace(b.Title); t != "" {
			c.Meta.Title = t
		}
		if b.Year > 0 {
			c.Meta.Year = b.Year
		}
	}
	cat, mt := int32(-1-rand.Int31n(1<<30)), c.Meta
	if f != nil {
		cat, mt = f.Q, a.catMeta(d, f)
	}
	// Постер: только если своего ещё нет
	var im *Img
	a.st.mu.RLock()
	_, has := a.st.d.Posters[cat]
	a.st.mu.RUnlock()
	if c.Poster != "" && !has {
		if p, err := getText(c.Poster, 20<<20); err == nil {
			if p, err = readUpload(strings.NewReader(string(p))); err == nil {
				if x, err := a.saveImage("images", "cat-"+strconv.Itoa(int(cat)), p); err == nil {
					im = &x
				}
			}
		}
	}
	n := a.addLinks(cat, mt, l)
	if n == 0 && im == nil {
		http.Error(w, "Добавлять нечего: видео уже есть, а новой картинки на странице нет", 400)
		return
	}
	if im != nil {
		a.st.change(false, func(x *Data) {
			if x.Posters == nil {
				x.Posters = map[int32]Img{}
			}
			x.Posters[cat] = *im
		})
	}
	_ = a.st.save()
	if n > 0 {
		a.sc.start(false)
	}
	logf("Релиз по ссылке: «%s», видео: %d", mt.Title, n)
	o := M{"Added": n, "Poster": im != nil}
	if f != nil {
		o["Film"] = f.Q
	} else {
		a.st.mu.RLock()
		for id, m := range a.st.d.Movies {
			if m.Link != nil && m.Link.Cat == cat && !m.Link.Hide {
				o["Movie"] = id
			}
		}
		a.st.mu.RUnlock()
	}
	writeJSON(w, o)
}
