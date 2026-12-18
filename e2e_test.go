package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNames(t *testing.T) {
	for in, want := range map[string]string{
		`M:\Фильмы\Мой фильм (2024).mkv`: "Мой фильм", "Film.Two.2023.1080p.mp4": "Film Two", "2012.mkv": "2012", "Без года.avi": "Без года"} {
		if g, _ := titleFromPath(in); g != want {
			t.Errorf("%s: %q, нужно %q", in, g, want)
		}
	}
	if naturalCmp("фильм 2", "фильм 10") >= 0 {
		t.Error("порядок чисел")
	}
	if m := parseNFO([]byte("<movie><title>\xcf\xf0\xe8\xe2\xe5\xf2</title></movie>")); m == nil || m.Title != "Привет" {
		t.Errorf("windows-1251: %+v", m)
	}
	if m := parseNFO([]byte("мусор")); m != nil {
		t.Error("мусор принят за NFO")
	}
	if !checkPass(hashPass("секрет1"), "секрет1") || checkPass(hashPass("a"), "b") || checkPass("", "") {
		t.Error("пароли")
	}
}

// TestAll проходит весь путь: папка с фильмом → сканирование → вход → просмотр кусками → файл пропал и вернулся
func TestAll(t *testing.T) {
	ff := tool("ffmpeg")
	if ff == "" || tool("ffprobe") == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("в сборке нет ffmpeg")
		}
		t.Skip("нет ffmpeg")
	}
	tmp := t.TempDir()
	lib := filepath.Join(tmp, "Фильмы и кино")
	dir := filepath.Join(lib, "Проба (2024)")
	_ = os.MkdirAll(dir, 0o755)
	film := filepath.Join(dir, "Проба (2024).mkv")
	if out, err := exec.Command(ff, "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=s=320x180:r=25:d=40", "-f", "lavfi", "-i", "sine=d=40", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-g", "50", "-c:a", "ac3", film).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	_ = os.WriteFile(filepath.Join(dir, "movie.nfo"), []byte("<movie><title>Проба</title><year>2024</year><actor><name>А Б</name></actor></movie>"), 0o644)
	im := image.NewRGBA(image.Rect(0, 0, 400, 600))
	im.Set(1, 1, color.White)
	var jb bytes.Buffer
	_ = jpeg.Encode(&jb, im, nil)
	_ = os.WriteFile(filepath.Join(dir, "poster.jpg"), jb.Bytes(), 0o644)

	st, err := openStore(filepath.Join(tmp, "data"))
	if err != nil {
		t.Fatal(err)
	}
	a := &App{st: st, quit: make(chan struct{}), sceneFail: map[string]time.Time{}}
	a.hls = newHLS(a)
	a.sc = &Scanner{a: a}
	st.change(false, func(d *Data) {
		d.Config.Libraries = []Library{{"lib", "Фильмы", []string{lib}}}
		d.Users["u"] = &User{ID: "u", Name: "Олег", Pass: hashPass("secret1"), Admin: true}
	})
	srv := httptest.NewServer(a)
	defer srv.Close()
	defer a.hls.closeAll()
	// Свежие файлы сервер считает ещё копируемыми
	old := time.Now().Add(-time.Minute)
	_ = filepath.Walk(lib, func(p string, i os.FileInfo, err error) error {
		if err == nil && !i.IsDir() {
			return os.Chtimes(p, old, old)
		}
		return err
	})
	a.sc.run(false)

	tok := ""
	call := func(method, path string, body string, want int) []byte {
		t.Helper()
		if strings.HasPrefix(path, "/") {
			path = srv.URL + path
		}
		r, _ := http.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", `MediaBrowser Client="t", Device="d", DeviceId="dev", Version="1", Token="`+tok+`"`)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != want {
			t.Fatalf("%s %s: %d %.200s", method, path, res.StatusCode, b)
		}
		return b
	}
	call("GET", "/Items", "", 401)
	var au struct{ AccessToken string }
	_ = json.Unmarshal(call("POST", "/Users/AuthenticateByName", `{"Username":"Олег","Pw":"secret1"}`, 200), &au)
	tok = au.AccessToken
	get := func() map[string]any {
		var l struct{ Items []map[string]any }
		_ = json.Unmarshal(call("GET", "/Items?IncludeItemTypes=Movie&Fields=Overview,People", "", 200), &l)
		if len(l.Items) != 1 || l.Items[0]["Name"] != "Проба" {
			t.Fatalf("список: %v", l.Items)
		}
		return l.Items[0]
	}
	it := get()
	id := it["Id"].(string)
	if it["RunTimeTicks"].(float64) < 39e7 {
		t.Error("длительность", it["RunTimeTicks"])
	}
	call("GET", "/Items/"+id+"/Images/Primary?maxHeight=300", "", 200)
	if b := call("GET", "/Videos/"+id+"/stream?static=true", "", 200); len(b) < 10000 {
		t.Error("файл не отдан")
	}
	for _, opt := range []string{"AllowVideoStreamCopy=true&MaxAudioChannels=6", "MaxHeight=120&MaxWidth=214&VideoBitrate=400000"} {
		base, _ := url.Parse(srv.URL + "/Videos/" + id + "/master.m3u8?" + opt + "&PlaySessionId=p" + opt[:1] + "&DeviceId=dev")
		last := func(b []byte) []string {
			var o []string
			for _, l := range strings.Split(string(b), "\n") {
				if l != "" && l[0] != '#' {
					o = append(o, l)
				}
			}
			return o
		}
		v, _ := base.Parse(last(call("GET", base.String(), "", 200))[0])
		seg := last(call("GET", v.String(), "", 200))
		if len(seg) < 9 {
			t.Fatalf("кусков %d", len(seg))
		}
		for _, n := range []int{0, 1, 2, len(seg) - 1, 4, 3} { // подряд и с перемоткой
			u, _ := v.Parse(seg[n])
			t0 := time.Now()
			if b := call("GET", u.String(), "", 200); len(b) < 2000 || len(b)%188 != 0 || b[0] != 0x47 {
				t.Errorf("%s: кусок %d: %d байт", opt, n, len(b))
			}
			t.Logf("%s кусок %d: %v", opt[:8], n, time.Since(t0))
		}
	}
	a.hls.closeAll()
	if l, _ := os.ReadDir(a.hls.dir); len(l) != 0 {
		t.Errorf("временные файлы не удалены: %d", len(l))
	}

	// Диск отключили — фильм на месте и без пометки; файл убрали — остался с пометкой; вернули — пометка снята
	away := filepath.Join(tmp, "away")
	if err := os.Rename(lib, away); err != nil {
		t.Fatal(err)
	}
	a.sc.run(false)
	if x := get()["Taglines"].([]any); len(x) != 0 {
		t.Error("диск отключён, а фильм помечен")
	}
	_ = os.Rename(away, lib)
	_ = os.WriteFile(filepath.Join(lib, "другое.txt"), []byte("x"), 0o644)
	_ = os.Rename(dir, away)
	a.sc.run(false)
	if x := get()["Taglines"].([]any); len(x) != 1 {
		t.Error("нет пометки о пропавшем файле")
	}
	_ = os.Rename(away, dir+" новая")
	a.sc.run(false)
	if x := get(); len(x["Taglines"].([]any)) != 0 || x["Id"] != id {
		t.Error("фильм не вернулся")
	}
	if err := st.save(); err != nil {
		t.Fatal(err)
	}
	if st2, err := openStore(st.dir); err != nil || len(st2.d.Movies) != 1 {
		t.Error("база не читается", err)
	}
}

// TestCloudFile: содержимое точное при любых перемотках
func TestCloudFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	src := make([]byte, 23<<20+777)
	for i := range src {
		src[i] = byte(i*7 + i>>13)
	}
	_ = os.WriteFile(p, src, 0o644)
	f, _ := os.Open(p)
	c := newCloudFile(p, f, int64(len(src)))
	if b, err := io.ReadAll(c); err != nil || !bytes.Equal(b, src) {
		t.Fatal("подряд", err, len(b))
	}
	for i := 0; i < 60; i++ {
		at := (i * 7919777) % len(src)
		n := (i * 991 * 331) % (3 << 20)
		if at+n > len(src) {
			n = len(src) - at
		}
		_, _ = c.Seek(int64(at), io.SeekStart)
		b := make([]byte, n)
		if _, err := io.ReadFull(c, b); err != nil || !bytes.Equal(b, src[at:at+n]) {
			t.Fatal("перемотка", at, n, err)
		}
	}
	c.Close()
	// Файл обрезали во время чтения — ошибка, а не тихий обрыв
	f, _ = os.Open(p)
	c = newCloudFile(p, f, int64(len(src)))
	_ = os.Truncate(p, 10<<20)
	if _, err := io.Copy(io.Discard, c); err == nil {
		t.Error("обрезанный файл принят за целый")
	}
	c.Close()
}
