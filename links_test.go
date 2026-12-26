package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHide(t *testing.T) {
	if g := hideKeys("ошибка http://u:p@h:1/a/b.mkv?api_key=123: конец"); strings.Contains(g, "123") || strings.Contains(g, "u:p") || !strings.Contains(g, "h:1/a/b.mkv") {
		t.Error(g)
	}
}

// TestLinks: видео с двумя озвучками лежит на чужом сервере; добавляем его ссылкой, с медиасервера и с архива, потом смотрим
func TestLinks(t *testing.T) {
	ff := tool("ffmpeg")
	if ff == "" || tool("ffprobe") == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("в сборке нет ffmpeg")
		}
		t.Skip("нет ffmpeg")
	}
	tmp := t.TempDir()
	mk := func(name string, a ...string) {
		if out, err := exec.Command(ff, append(append([]string{"-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=s=320x180:r=25:d=30", "-f", "lavfi", "-i", "sine=f=300:d=30", "-f", "lavfi", "-i", "sine=f=900:d=30", "-map", "0", "-map", "1", "-map", "2",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-c:a", "aac", "-metadata:s:a:0", "language=rus", "-metadata:s:a:1", "language=eng"}, a...), filepath.Join(tmp, name))...).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
	mk("a.mkv")
	mk("b.mp4")
	mk("s.m3u8", "-f", "hls", "-hls_time", "4", "-hls_list_size", "0", "-map", "-0:a:1")
	ranges := 0
	far := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, tok := strings.ToLower(r.URL.Path), strings.Contains(r.Header.Get("Authorization"), `Token="T"`) || r.URL.Query().Get("api_key") == "T"
		if r.Header.Get("Range") != "" {
			ranges++
		}
		js := func(s string) { w.Header().Set("Content-Type", "application/json"); _, _ = io.WriteString(w, s) }
		switch {
		case strings.HasPrefix(p, "/files/"):
			http.ServeFile(w, r, filepath.Join(tmp, filepath.Base(r.URL.Path)))
		case p == "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<html><title>x</title><script type="application/ld+json">{"@context":"x","@graph":[{"@type":"Movie","name":"Матрица","datePublished":"1999-03-31","actor":[{"@type":"Person","name":"Киану Ривз"}],"image":{"url":"/files/none.png"}}]}</script></html>`)
		case p == "/users/authenticatebyname":
			js(`{"AccessToken":"T","User":{"Id":"U"}}`)
		case strings.HasPrefix(p, "/metadata/"):
			js(`{"metadata":{"title":"Немой фильм (1902)","description":["<p>Старое кино.</p>"],"creator":["a","b"]},"files":[{"name":"b.mp4","size":"100"},{"name":"b_512kb.mp4","size":"10"},{"name":"b.ogv","size":"900"},{"name":"x.png","size":"5"}]}`)
		case strings.HasPrefix(p, "/download/"):
			http.ServeFile(w, r, filepath.Join(tmp, "b.mp4"))
		case !tok:
			http.Error(w, "no", 401)
		case p == "/users/u/items/00000000000000000000000000000abc":
			js(`{"Id":"00000000000000000000000000000abc","Name":"Сериал","Type":"Series"}`)
		case p == "/users/u/items" && r.URL.Query().Get("SearchTerm") != "":
			js(`{"Items":[{"Id":"00000000000000000000000000000abc","Name":"Сериал","Type":"Series","ProductionYear":2001}]}`)
		case p == "/users/u/items":
			js(`{"Items":[{"Id":"e1","Type":"Episode","IndexNumber":1,"ParentIndexNumber":1,"MediaSources":[{"Id":"e1","Container":"mkv"}]},{"Id":"e2","Type":"Episode","IndexNumber":2,"ParentIndexNumber":1,"MediaSources":[{"Id":"m1","Name":"LostFilm","Container":"mkv"},{"Id":"m2","Name":"Кубик","Container":"mkv"}]}]}`)
		case strings.HasPrefix(p, "/videos/e"):
			http.ServeFile(w, r, filepath.Join(tmp, "a.mkv"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer far.Close()
	defer func(o string) { archiveBase = o }(archiveBase)

	// Маленький каталог
	b := newCatBuilder()
	b.films[1] = &CatFilm{Q: 1, Kind: kFilm, Title: "Матрица", Date: "1999-03-31", KP: "301", Upd: 1, TUpd: 1}
	b.films[2] = &CatFilm{Q: 2, Kind: kSeries, Title: "Сериал", Date: "2001", Upd: 1, TUpd: 1}
	dir := filepath.Join(tmp, "data")
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{dir: dir, ext: map[string]*App{}, errs: map[string]string{}}
	m.cat = newCatalog(m)
	_ = os.MkdirAll(m.cat.dir, 0o755)
	cf := filepath.Join(m.cat.dir, "catalog.jsonl.gz")
	if _, err := b.save(cf); err != nil || !m.cat.use(cf) {
		t.Fatal(err)
	}
	a := &App{st: st, mgr: m, quit: make(chan struct{}), sceneFail: map[string]time.Time{}}
	a.hls = newHLS(a)
	a.sc = &Scanner{a: a}
	m.main = a
	m.publish()
	defer func() { m.cat.cur.Swap(nil).drop() }() // Windows не удалит открытый файл
	st.change(false, func(d *Data) {
		d.Config.Catalog = true
		d.Users["u"] = &User{ID: "u", Name: "a", Pass: hashPass("secret1"), Admin: true}
		d.Users["v"] = &User{ID: "v", Name: "v", Pass: hashPass("secret1")}
	})
	srv := httptest.NewServer(a)
	defer srv.Close()
	defer a.hls.closeAll()
	tok := a.newToken("u", authInfo{})
	call := func(method, p, body string, want int) []byte {
		t.Helper()
		r, _ := http.NewRequest(method, srv.URL+p, strings.NewReader(body))
		r.Header.Set("Authorization", `MediaBrowser DeviceId="dev", Token="`+tok+`"`)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		x, _ := io.ReadAll(res.Body)
		if res.StatusCode != want {
			t.Fatalf("%s %s: %d, нужно %d: %.300s", method, p, res.StatusCode, want, x)
		}
		return x
	}
	type film struct {
		Kinopoisk string
		Videos    []struct {
			MovieId, Label, Error string
			Season, Episode       int
			Audio                 []string
		}
	}
	get := func(q int) (f film) {
		_ = json.Unmarshal(call("GET", fmt.Sprintf("/Catalog/Film/%d", q), "", 200), &f)
		return
	}
	probe := func() {
		var ids []string
		st.mu.RLock()
		for id := range st.d.Movies {
			ids = append(ids, id)
		}
		st.mu.RUnlock()
		for _, id := range ids {
			a.probeMovie(id)
		}
	}

	// Прямые ссылки: MKV, MP4 и поток
	for _, f := range []string{"a.mkv", "b.mp4", "s.m3u8"} {
		call("POST", "/Catalog/Film/1/link", `{"URL":"`+far.URL+`/files/`+f+`","Label":"`+f+`"}`, 200)
	}
	call("POST", "/Catalog/Film/1/link", `{"URL":"`+far.URL+`/files/a.mkv"}`, 400) // уже есть
	if x := call("POST", "/Catalog/Film/1/link", `{"URL":"`+far.URL+`/page"}`, 400); !strings.Contains(string(x), "страница сайта") {
		t.Error(string(x))
	}
	call("POST", "/Catalog/Film/1/link", `{"URL":"file:///etc/passwd"}`, 400)
	probe()
	f := get(1)
	if len(f.Videos) != 3 || len(f.Videos[0].Audio) != 2 || f.Kinopoisk != "https://www.kinopoisk.ru/film/301/" {
		t.Fatalf("%+v", f)
	}
	for _, v := range f.Videos {
		for _, q := range []string{"AllowVideoStreamCopy=true&AudioStreamIndex=1", "AllowVideoStreamCopy=true&AudioStreamIndex=2"} {
			if v.Label == "s.m3u8" && strings.HasSuffix(q, "2") {
				continue
			}
			q += "&PlaySessionId=" + v.MovieId + q[len(q)-1:]
			pl := string(call("GET", "/Videos/"+v.MovieId+"/main.m3u8?"+q, "", 200))
			var seg []string
			for _, l := range strings.Split(pl, "\n") {
				if l != "" && l[0] != '#' {
					seg = append(seg, l)
				}
			}
			for _, n := range []int{0, 1, len(seg) - 1} {
				if x := call("GET", "/Videos/"+v.MovieId+"/"+seg[n], "", 200); len(x) < 2000 || x[0] != 0x47 {
					t.Errorf("%s %s кусок %d: %d байт", v.Label, q, n, len(x))
				}
			}
			t.Log(v.Label, "кусков", len(seg))
		}
	}
	src, _ := os.ReadFile(filepath.Join(tmp, "a.mkv"))
	if x := call("GET", "/Videos/"+f.Videos[0].MovieId+"/stream?static=true", "", 200); len(x) != len(src) {
		t.Error("файл через сервер", len(x), len(src))
	}
	call("GET", "/Videos/"+f.Videos[2].MovieId+"/stream?static=true", "", 404)
	if x := call("GET", "/Items/"+f.Videos[0].MovieId, "", 200); strings.Contains(string(x), far.URL) {
		t.Error("адрес виден зрителю")
	}
	var l struct{ TotalRecordCount int }
	if _ = json.Unmarshal(call("GET", "/Items?IncludeItemTypes=Movie", "", 200), &l); l.TotalRecordCount != 1 {
		t.Error("в общем списке", l.TotalRecordCount)
	}

	// Медиасервер: сериал целиком, у второй серии две озвучки
	call("POST", "/am/source", `{"Base":"`+far.URL+`/web/#/home","User":"x","Pass":"y"}`, 204)
	if x := string(call("GET", "/Catalog/Film/2/find", "", 200)); !strings.Contains(x, `"Series":true`) {
		t.Error(x)
	}
	call("POST", "/Catalog/Import", `{"URL":"`+far.URL+`/web/index.html#!/details?id=00000000000000000000000000000abc&serverId=1"}`, 200)
	call("POST", "/Catalog/Film/2/link", `{"URL":"`+far.URL+`/web/#/details?id=00000000000000000000000000000abc"}`, 200)
	probe()
	if s := get(2); len(s.Videos) != 3 || s.Videos[1].Episode != 2 || s.Videos[1].Label != "LostFilm" && s.Videos[1].Label != "Кубик" || len(s.Videos[2].Audio) != 2 {
		t.Errorf("%+v", s)
	}
	if x := call("GET", "/Items?IncludeItemTypes=Movie", "", 200); strings.Contains(string(x), `"T"`) || strings.Contains(string(x), "api_key") {
		t.Error("ключ виден")
	}

	// Релиз по ссылке
	x := call("POST", "/Catalog/Import", `{"URL":"`+far.URL+`/page"}`, 200)
	if !strings.Contains(string(x), `"Videos":0`) || !strings.Contains(string(x), `"Id":1`) || !strings.Contains(string(x), "Киану") {
		t.Error(string(x))
	}
	call("POST", "/Catalog/Import", `{"URL":"https://www.kinopoisk.ru/film/301/"}`, 400)
	archiveBase = strings.Replace(far.URL, "127.0.0.1", "localhost", 1)
	x = call("POST", "/Catalog/Import", `{"URL":"`+archiveBase+`/details/abc"}`, 200)
	if !strings.Contains(string(x), `"Videos":1`) || !strings.Contains(string(x), "Старое кино") || !strings.Contains(string(x), `"Year":1902`) {
		t.Error(string(x))
	}
	var ap struct {
		Movie string
		Added int
	}
	_ = json.Unmarshal(call("POST", "/Catalog/Import/Apply", `{"URL":"`+archiveBase+`/details/abc"}`, 200), &ap)
	probe()
	if mv, ok := a.snap(ap.Movie); !ok || ap.Added != 1 || mv.Probe == nil {
		t.Error("архив", ap, mv.ProbeErr)
	}

	// Удаление и права
	tok = a.newToken("v", authInfo{})
	call("POST", "/Catalog/Film/1/link", `{"URL":"x"}`, 403)
	call("POST", "/Catalog/Import", `{"URL":"x"}`, 403)
	call("GET", "/am/source", "", 403)
	call("GET", "/Videos/"+f.Videos[0].MovieId+"/main.m3u8?AllowVideoStreamCopy=true", "", 200)
	tok = a.newToken("u", authInfo{})
	call("DELETE", "/am/movie/"+ap.Movie, "", 204)
	call("DELETE", "/Catalog/Film/1/link/"+f.Videos[0].MovieId, "", 204)
	if _ = json.Unmarshal(call("GET", "/Items?IncludeItemTypes=Movie", "", 200), &l); l.TotalRecordCount != 2 {
		t.Error("после удаления в списке", l.TotalRecordCount)
	}
	call("DELETE", "/am/source/"+a.sources()[0].ID, "", 204)
	if s := get(2); len(s.Videos) != 0 {
		t.Error("видео удалённого сервера остались")
	}
	a.sc.run(false) // сканирование не трогает ссылки
	if len(get(1).Videos) != 2 || ranges == 0 {
		t.Error("ссылки пропали", ranges)
	}
	if strings.Contains(logTail(), "api_key=") {
		t.Error("ключ в журнале")
	}
}
