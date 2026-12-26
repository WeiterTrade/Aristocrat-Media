package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeWiki отвечает как Википедия и Викиданные (формат снят с настоящих ответов)
func fakeWiki(t *testing.T) *httptest.Server {
	item := func(q int) string {
		return fmt.Sprintf(`{"mainsnak":{"datavalue":{"value":{"id":"Q%d"}}},"rank":"normal"}`, q)
	}
	str := func(s string) string {
		return fmt.Sprintf(`{"mainsnak":{"datavalue":{"value":%q}},"rank":"normal"}`, s)
	}
	day := func(s string, p int) string {
		return fmt.Sprintf(`{"mainsnak":{"datavalue":{"value":{"time":"+%sT00:00:00Z","precision":%d}}},"rank":"normal"}`, s, p)
	}
	ent := map[string]string{
		"Q1": `"labels":{"en":{"value":"The Matrix"}},"sitelinks":{"ruwiki":{"title":"Матрица (фильм)"},"enwiki":{"title":"x"},"dewiki":{"title":"x"}},"claims":{"P577":[` + day("1999-07-14", 11) + `,` + day("1999-03-31", 11) + `,` + day("1999-00-00", 9) + `],"P136":[` + item(20) + `],"P495":[` + item(21) + `],"P57":[` + item(30) + `],"P345":[` + str("tt0133093") + `],"P2047":[{"mainsnak":{"datavalue":{"value":{"amount":"+136","unit":"http://www.wikidata.org/entity/Q7727"}}},"rank":"normal"}],
			"P161":[{"mainsnak":{"datavalue":{"value":{"id":"Q32"}}},"rank":"normal","qualifiers":{"P1545":[{"datavalue":{"value":"2"}}]}},{"mainsnak":{"datavalue":{"value":{"id":"Q31"}}},"rank":"normal","qualifiers":{"P453":[{"datavalue":{"value":{"id":"Q22"}}}],"P1545":[{"datavalue":{"value":"1"}}]}},{"mainsnak":{},"rank":"normal"}]}`,
		"Q2":  `"labels":{},"sitelinks":{"ruwiki":{"title":"Сериал"}},"claims":{"P580":[` + day("2001-05-00", 10) + `],"P161":[` + item(31) + `]}`,
		"Q20": `"labels":{"ru":{"value":"научно-фантастический боевик"}}`, "Q21": `"labels":{"ru":{"value":"США"}}`, "Q22": `"labels":{"ru":{"value":"Нео"}}`,
		"Q30": `"labels":{"ru":{"value":"Режиссёр Один"}},"claims":{},"sitelinks":{}`,
		"Q31": `"labels":{"ru":{"value":"Киану Ривз"}},"claims":{"P569":[` + day("1964-09-02", 11) + `],"P19":[` + item(23) + `],"P18":[` + str("Keanu.jpg") + `]},"sitelinks":{"ruwiki":{"title":"Ривз, Киану"}}`,
		"Q32": `"labels":{"mul":{"value":"Laurence"}},"claims":[],"sitelinks":[]`, "Q23": `"labels":{"ru":{"value":"Бейрут"}}`,
	}
	n := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/img/") {
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n0000"))
			return
		}
		if n++; n == 2 { // сбой посреди работы не должен ничего ломать
			http.Error(w, "busy", 429)
			return
		}
		if !strings.Contains(r.UserAgent(), "https://") {
			t.Error("нет адреса для связи в User-Agent")
		}
		switch q := r.FormValue; {
		case q("generator") == "embeddedin":
			p := map[string]string{"Шаблон:Фильм": `{"title":"Матрица (фильм)","pageprops":{"wikibase_item":"Q1"}}`, "Шаблон:Телесериал": `{"title":"Сериал","pageprops":{"wikibase_item":"Q2"}}`}[q("geititle")]
			if p == "" {
				p = `{"title":"Прочее ` + q("geititle") + `","pageprops":{"wikibase_item":"Q9` + fmt.Sprint(len(q("geititle"))) + `"}}`
			}
			if q("geititle") == "Шаблон:Фильм" && q("geicontinue") == "" {
				fmt.Fprint(w, `{"continue":{"geicontinue":"0|5","continue":"-||"},"query":{"pages":[]}}`)
				return
			}
			fmt.Fprintf(w, `{"query":{"pages":[%s]}}`, p)
		case q("prop") == "extracts":
			fmt.Fprint(w, `{"query":{"redirects":[{"from":"Ривз, Киану","to":"Киану Ривз"}],"pages":[{"title":"Матрица (фильм)","extract":"Хакер узнаёт правду."},{"title":"Киану Ривз","extract":"Канадский актёр."},{"title":"Нет","missing":true}]}}`)
		case q("action") == "wbgetentities":
			var o []string
			for _, id := range strings.Split(q("ids"), "|") {
				b := ent[id]
				if b == "" {
					b = `"missing":true`
				}
				o = append(o, fmt.Sprintf("%q:{%s}", id, b))
			}
			fmt.Fprintf(w, `{"entities":{%s}}`, strings.Join(o, ","))
		default:
			t.Error("неожиданный запрос", r.Form)
		}
	}))
}

func TestCatalog(t *testing.T) {
	wiki := fakeWiki(t)
	defer wiki.Close()
	pub := filepath.Join(t.TempDir(), "pub")
	_ = os.MkdirAll(pub, 0o755)
	out := filepath.Join(pub, "catalog.jsonl.gz")
	for i := 0; i < 2; i++ { // второй раз — поверх прошлого каталога
		b := newCatBuilder()
		b.wiki, b.data, b.pause = wiki.URL, wiki.URL, 0
		if i == 1 {
			if err := b.load(out); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.build(time.Minute); err != nil {
			t.Fatal(err)
		}
		h, err := b.save(out)
		if err != nil || h.Waiting != 0 || h.Films < 5 {
			t.Fatalf("%+v %v", h, err)
		}
		sum, size, _ := fileSum(out)
		j, _ := json.Marshal(catInfo{h, sum, size})
		_ = os.WriteFile(filepath.Join(pub, "catalog.json"), j, 0o644)
	}
	site := httptest.NewServer(http.FileServer(http.Dir(pub)))
	defer site.Close()

	dir := t.TempDir()
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{dir: dir, ext: map[string]*App{}, errs: map[string]string{}}
	m.cat = newCatalog(m)
	m.cat.imgs = wiki.URL + "/img/"
	a := &App{st: st, mgr: m, quit: make(chan struct{})}
	a.hls = newHLS(a)
	a.sc = &Scanner{a: a}
	m.main = a
	m.publish()
	defer func() { m.cat.cur.Swap(nil).drop() }() // Windows не удалит открытый файл
	st.change(false, func(d *Data) {
		d.Users["u"] = &User{ID: "u", Name: "a", Pass: hashPass("secret1"), Admin: true}
		d.Movies["f1"] = &Movie{ID: "f1", Path: "/x/m.mkv", Nfo: &Meta{Title: "Матрица", Year: 1999}}
	})
	srv := httptest.NewServer(a)
	defer srv.Close()
	tok := a.newToken("u", authInfo{})
	call := func(method, p, body string, want int) M {
		t.Helper()
		r, _ := http.NewRequest(method, srv.URL+p, strings.NewReader(body))
		r.Header.Set("Authorization", `MediaBrowser Token="`+tok+`"`)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s: %d, нужно %d", p, res.StatusCode, want)
		}
		var o M
		_ = json.NewDecoder(res.Body).Decode(&o)
		return o
	}
	call("GET", "/Catalog", "", 404)
	call("POST", "/am/catalog", `{"On":true,"URL":"ftp://x"}`, 400)
	call("POST", "/am/catalog", `{"On":true,"URL":"`+site.URL+`"}`, 204)
	call("GET", "/Catalog", "", 503)
	m.cat.step()
	if s := call("GET", "/Catalog/State", "", 200); s["Ready"] != true || s["Error"] != "" {
		t.Fatal(s)
	}
	f := call("GET", "/Catalog/Film/1", "", 200)
	j, _ := json.Marshal(f)
	for _, w := range []string{`"Name":"Матрица"`, `"OriginalTitle":"The Matrix"`, `"Date":"1999-03-31"`, `"Minutes":136`, `"Role":"Нео"`, `"Overview":"Хакер`, `"Боевик"`, `"Фантастика"`, `"США"`, `"MovieId":"f1"`, `"Режиссёр Один"`} {
		if !strings.Contains(string(j), w) {
			t.Errorf("нет %s в %s", w, j)
		}
	}
	if c := f["Cast"].([]any); len(c) != 2 || c[0].(M)["Name"] != "Киану Ривз" {
		t.Error("порядок актёров", c)
	}
	p := call("GET", "/Catalog/Person/31", "", 200)
	if p["Overview"] != "Канадский актёр." || p["Place"] != "Бейрут" || len(p["Items"].([]any)) != 2 {
		t.Error(p)
	}
	for q, n := range map[string]float64{"search=матр": 1, "search=matrix": 1, "kind=2": 1, "genre=Боевик": 1, "from=1990&to=1999": 1, "video=1": 1, "search=ривз": 0, "sort=new&limit=1": 6} {
		if r := call("GET", "/Catalog?"+strings.NewReplacer("матр", "%D0%BC%D0%B0%D1%82%D1%80", "ривз", "%D1%80%D0%B8%D0%B2%D0%B7", "Боевик", "%D0%91%D0%BE%D0%B5%D0%B2%D0%B8%D0%BA").Replace(q), "", 200); r["Total"] != n {
			t.Error(q, r["Total"], "нужно", n)
		} else if q == "search=ривз" && len(r["People"].([]any)) != 1 {
			t.Error("актёр не найден")
		}
	}
	call("GET", "/Catalog/Image/p31", "", 200)
	call("GET", "/Catalog/Image/p30", "", 404)
	// Испорченная загрузка не портит рабочий каталог
	_ = os.WriteFile(out, []byte("мусор"), 0o644)
	_ = os.WriteFile(filepath.Join(pub, "catalog.json"), []byte(`{"sha256":"`+strings.Repeat("0", 64)+`","size":10}`), 0o644)
	m.cat.next = time.Time{}
	m.cat.step()
	call("GET", "/Catalog/Film/1", "", 200)
	m.cat.cur.Swap(nil).drop()
	m.cat.next = time.Now().Add(time.Hour)
	m.cat.step()
	call("GET", "/Catalog/Film/1", "", 200)
	call("POST", "/am/catalog", `{"On":false}`, 204)
	call("GET", "/Catalog/Image/p31", "", 404)
}
