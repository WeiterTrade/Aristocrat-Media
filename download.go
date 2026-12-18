package main

import (
	"archive/zip"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Скачивание фильма целиком: видео, обложки, NFO, сцены, фото и биографии актёров —
// в том же виде, в каком их сохраняет Adult Аристократ, чтобы читала его офлайн-библиотека.

func safeName(s string) string {
	s = strings.Map(func(c rune) rune {
		if c < 32 || strings.ContainsRune(`<>:"/\|?*`, c) {
			return '_'
		}
		return c
	}, s)
	if s = strings.TrimRight(strings.TrimSpace(s), ". "); s == "" {
		return "_"
	}
	return s
}

func actorFile(n string) string { return strings.ReplaceAll(safeName(n), " ", "_") }

func esc(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(strings.TrimSpace(s)))
	return strings.ReplaceAll(b.String(), "&#xA;", "\n")
}

func buildNFO(m *Meta, run float64, photo func(string) bool) string {
	var b strings.Builder
	tag := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			fmt.Fprintf(&b, "    <%s>%s</%s>\n", k, esc(v), k)
		}
	}
	each := func(k string, l []string) {
		for _, v := range l {
			tag(k, v)
		}
	}
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>\n<movie>\n")
	tag("title", m.Title)
	tag("originaltitle", m.OrigTitle)
	tag("sorttitle", m.SortTitle)
	tag("mpaa", m.MPAA)
	tag("plot", m.Plot)
	tag("tagline", m.Tagline)
	tag("premiered", m.Premiered)
	if m.Year > 0 {
		tag("year", fmt.Sprint(m.Year))
	}
	each("country", m.Countries)
	each("studio", m.Studios)
	each("genre", m.Genres)
	each("tag", m.Tags)
	for _, s := range m.Sets {
		fmt.Fprintf(&b, "    <set><name>%s</name></set>\n", esc(s))
	}
	if m.Rating > 0 {
		tag("rating", fmt.Sprint(m.Rating))
	}
	if run > 0 {
		tag("runtime", fmt.Sprint(int(run/60)))
	}
	each("trailer", m.Trailers)
	for k, v := range m.IDs {
		fmt.Fprintf(&b, "    <uniqueid type=\"%s\">%s</uniqueid>\n", esc(strings.ToLower(k)), esc(v))
	}
	for _, p := range m.People {
		switch p.Type {
		case "Director":
			tag("director", p.Name)
		case "Writer":
			tag("credits", p.Name)
		default:
			fmt.Fprintf(&b, "    <actor>\n        <name>%s</name>\n", esc(p.Name))
			if p.Role != "" {
				fmt.Fprintf(&b, "        <role>%s</role>\n", esc(p.Role))
			}
			if photo(p.Name) {
				fmt.Fprintf(&b, "        <thumb>.actors/%s.jpg</thumb>\n", esc(actorFile(p.Name)))
			}
			b.WriteString("    </actor>\n")
		}
	}
	b.WriteString("</movie>\n")
	return b.String()
}

func buildChapters(l []Chapter) string {
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<Chapters>\n  <EditionEntry>\n")
	for i, c := range l {
		n := c.Name
		if n == "" {
			n = fmt.Sprintf("Сцена %d", i+1)
		}
		ms := int64(c.Start * 1000)
		fmt.Fprintf(&b, "    <ChapterAtom>\n      <ChapterTimeStart>%02d:%02d:%02d.%03d000000</ChapterTimeStart>\n      <ChapterDisplay>\n        <ChapterString>%s</ChapterString>\n        <ChapterLanguage>rus</ChapterLanguage>\n      </ChapterDisplay>\n    </ChapterAtom>\n",
			ms/3600000, ms/60000%60, ms/1000%60, ms%1000, esc(n))
	}
	b.WriteString("  </EditionEntry>\n</Chapters>\n")
	return b.String()
}

func ruDay(s string) string {
	if len(s) != 10 {
		return ""
	}
	return s[8:] + "." + s[5:7] + "." + s[:4]
}

func buildBio(p *Person) string {
	t := strings.TrimSpace(p.Overview)
	if t == "" && p.Birth == "" && len(p.Places) == 0 {
		return ""
	}
	if !strings.HasPrefix(strings.ToLower(t), "биография") {
		t = "Биография\n" + t
	}
	if !strings.Contains(strings.ToLower(t), "краткая справка") && (p.Birth != "" || p.Death != "" || len(p.Places) > 0) {
		t += "\n\nКраткая справка:\n\n"
		if p.Birth != "" {
			t += "* Дата рождения: " + ruDay(p.Birth) + "\n"
		}
		if p.Death != "" {
			t += "* Дата смерти: " + ruDay(p.Death) + "\n"
		}
		if len(p.Places) > 0 {
			t += "* Место рождения: " + p.Places[0] + "\n"
		}
	}
	return strings.TrimSpace(t) + "\n"
}

// zipMovie отдаёт всё одним архивом, без сжатия и без временных файлов на сервере
func (a *App) zipMovie(w http.ResponseWriter, r *http.Request, id string) {
	m, ok := a.snap(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !a.reachable(&m) {
		http.Error(w, "файл временно недоступен", http.StatusNotFound)
		return
	}
	mt := m.meta()
	mt.Sets = m.sets()
	folder := mt.Title
	if mt.Year > 0 && !strings.Contains(folder, fmt.Sprint(mt.Year)) {
		folder += fmt.Sprintf(" (%d)", mt.Year)
	}
	folder = safeName(folder)
	file := safeName(m.fileName())
	base := strings.TrimSuffix(file, filepath.Ext(file))

	photos := map[string]Img{}
	bios := map[string]string{}
	a.st.mu.RLock()
	for _, p := range mt.People {
		pid := personID(p.Name)
		if x := a.st.people[pid]; x != nil && x.Photo.Path != "" {
			photos[p.Name] = x.Photo
		} else if x := a.st.d.People[pid]; x != nil && x.Image != nil {
			photos[p.Name] = *x.Image
		}
		if x := a.st.d.People[pid]; x != nil {
			if t := buildBio(x); t != "" {
				bios[p.Name] = t
			}
		}
	}
	a.st.mu.RUnlock()

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(folder+".zip"))
	if r.Method == "HEAD" {
		return
	}
	a.direct.Add(1)
	defer a.direct.Add(-1)
	z := zip.NewWriter(w)
	fail := func(err error) { // обрываем соединение: иначе браузер сохранит битый архив как целый
		logf("Скачивание архива прервано: %s: %v", mt.Title, err)
		panic(http.ErrAbortHandler)
	}
	add := func(name string, mod time.Time, src io.Reader) {
		e, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: mod})
		if err == nil {
			_, err = io.Copy(e, src)
		}
		if err != nil {
			fail(err)
		}
	}
	now := time.Now()
	text := func(name, s string) { add(folder+"/"+name, now, strings.NewReader(s)) }
	pic := func(name string, im Img) {
		if b, err := readSmall(im.Path, 64<<20); err == nil {
			add(folder+"/"+name, now, strings.NewReader(string(b)))
		}
	}
	for t, suf := range map[string]string{"Primary": "-poster", "Backdrop": "-fanart", "BoxRear": "-back", "Disc": "-disc"} {
		if im, ok := m.image(t); ok {
			e := strings.ToLower(filepath.Ext(im.Path))
			if !contains(picExt, e) {
				if e = ".jpg"; t == "Disc" {
					e = ".png"
				}
			}
			pic(base+suf+e, im)
		}
	}
	seen := map[string]bool{}
	for n, im := range photos {
		if f := actorFile(n); !seen[strings.ToLower(f)] {
			seen[strings.ToLower(f)] = true
			pic(".actors/"+f+".jpg", im)
		}
	}
	text(base+".nfo", buildNFO(&mt, runtimeOf(&m, &mt), func(n string) bool { _, ok := photos[n]; return ok }))
	if m.Probe != nil && len(m.Probe.Chapters) > 0 {
		text(base+".chapters.xml", buildChapters(m.Probe.Chapters))
	}
	for n, t := range bios { // как в приложении: .bio лежит рядом с папками фильмов
		add(".bio/"+actorFile(n)+".txt", now, strings.NewReader(t))
	}
	f, err := os.Open(m.Path)
	if err != nil {
		fail(err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		fail(err)
	}
	c := newCloudFile(m.Path, f, fi.Size())
	defer c.Close()
	defer func() { c.report(mt.Title) }()
	add(folder+"/"+file, fi.ModTime(), c)
	if err := z.Close(); err != nil {
		fail(err)
	}
	logf("Скачан архивом: %s", mt.Title)
}
