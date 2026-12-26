package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

type M = map[string]any

const ticks = 1e7

func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.0000000Z") }

func (a *App) serverID() string {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	return a.st.d.Config.ServerID
}

func (a *App) userDto(u *User) M {
	return M{"Id": u.ID, "Name": u.Name, "ServerId": a.serverID(), "HasPassword": true, "HasConfiguredPassword": true,
		"Policy":        M{"IsAdministrator": u.Admin, "IsDisabled": u.Disabled, "EnableContentDownloading": u.canLoad(), "EnableMediaPlayback": u.canPlay(), "EnableVideoPlaybackTranscoding": u.canTrans(), "EnableAllFolders": u.Admin || u.Libs == nil},
		"Configuration": M{"PlayDefaultAudioTrack": true}}
}

func (a *App) snap(id string) (Movie, bool) {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	if m := a.st.d.Movies[id]; m != nil {
		return *m, true
	}
	return Movie{}, false
}

// ServeHTTP — маршруты Jellyfin, которые нужны Adult Soft и видеоконвертеру (без учёта регистра)
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if e := recover(); e != nil {
			if e == http.ErrAbortHandler {
				panic(e)
			}
			logf("ошибка запроса %s: %v", r.URL.Path, e)
			http.Error(w, "ошибка сервера", 500)
		}
	}()
	w.Header().Set("X-Content-Type-Options", "nosniff")
	p := strings.Trim(r.URL.Path, "/")
	low := strings.ToLower(p)
	if low == "" || low == "web" || strings.HasPrefix(low, "web/") {
		a.page(w, r)
		return
	}
	low = strings.TrimPrefix(low, "emby/")
	if strings.HasPrefix(low, "srv/") && a.mgr != nil && a.id == "" {
		a.other(w, r, p)
		return
	}
	s := strings.Split(low, "/")
	q := map[string]string{}
	for k, v := range r.URL.Query() {
		if len(v) > 0 {
			q[strings.ToLower(k)] = strings.Join(v, ",")
		}
	}
	i := readAuth(r, q)
	at := func(n int) string {
		if n < len(s) {
			return s[n]
		}
		return ""
	}
	get, post := r.Method == "GET" || r.Method == "HEAD", r.Method == "POST"

	// ---- без входа ----
	switch {
	case low == "system/info/public":
		a.st.mu.RLock()
		c := a.st.d.Config
		a.st.mu.RUnlock()
		writeJSON(w, M{"ServerName": c.ServerName, "Version": "10.10.7", "ProductName": "Aristocrat Media", "Id": c.ServerID, "StartupWizardCompleted": true, "LocalAddress": ""})
		return
	case low == "system/ping":
		writeJSON(w, "Aristocrat Media")
		return
	case low == "users/public":
		writeJSON(w, []any{})
		return
	case post && low == "users/authenticatebyname":
		a.login(w, r, i)
		return
	case post && low == "users/authenticatewithquickconnect":
		a.quickLogin(w, r, i)
		return
	case s[0] == "quickconnect" && at(1) != "authorize":
		a.quick(w, r, at(1), q, nil)
		return
	case get && s[0] == "items" && at(2) == "images":
		a.image(w, r, at(1), at(3), at(4), q)
		return
	case get && s[0] == "catalog" && at(1) == "image" && a.mgr != nil && a.mgr.cat != nil && a.catalogOn():
		if im, ok := a.poster(at(2)); ok {
			a.serveImage(w, r, im, 500, 0)
			return
		}
		a.mgr.cat.image(w, r, at(2))
		return
	case get && s[0] == "users" && at(2) == "images":
		a.st.mu.RLock()
		var im *Img
		if x := a.st.d.Users[strings.ReplaceAll(at(1), "-", "")]; x != nil {
			im = x.Avatar
		}
		a.st.mu.RUnlock()
		if im == nil {
			http.NotFound(w, r)
			return
		}
		a.serveImage(w, r, *im, 0, 0)
		return
	case r.Method == "OPTIONS" && s[0] == "videos": // Chromecast
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Range, Content-Type")
		w.WriteHeader(204)
		return
	case s[0] == "am" && a.adminPublic(w, r, low):
		return
	}

	u := a.userOf(i.token)
	if v, ok := r.Context().Value(adminKey{}).(*User); ok {
		u = v // запрос пришёл со страницы основного сервера
	}
	if u == nil {
		u = a.adopt(i, clientIP(r))
	}
	if u == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	// Чужие данные видит только администратор
	uid := u.ID
	if x := strings.ReplaceAll(strings.ToLower(q["userid"]), "-", ""); x != "" && u.Admin {
		uid = a.realID(x)
	}
	if s[0] == "users" && len(at(1)) >= 32 {
		x := a.realID(strings.ReplaceAll(at(1), "-", ""))
		if x != u.ID && !u.Admin {
			http.Error(w, "forbidden", 403)
			return
		}
		uid = x
	}
	admin := func() bool {
		if !u.Admin {
			http.Error(w, "нужны права администратора", 403)
		}
		return u.Admin
	}
	ok := func() { w.WriteHeader(http.StatusNoContent) }

	edit := func() bool {
		if !u.canEdit() {
			http.Error(w, "нет права на редактирование", 403)
		}
		return u.canEdit()
	}
	// Фильм из раздела, который пользователю не разрешён, для него не существует
	if s[0] == "items" || s[0] == "videos" || s[0] == "edit" || s[0] == "userfavoriteitems" || s[0] == "userplayeditems" {
		if m, ok := a.snap(strings.ReplaceAll(at(1), "-", "")); ok && !u.sees(&m) {
			http.NotFound(w, r)
			return
		}
	}
	if s[0] == "videos" && get || s[0] == "items" && at(2) == "playbackinfo" {
		if !u.canPlay() {
			http.Error(w, "просмотр отключён администратором", 403)
			return
		}
		// Adult Аристократ при запрете скачивания пробует забрать фильм как просмотр
		if !u.canLoad() && (strings.HasPrefix(r.UserAgent(), "Java/") && strings.HasPrefix(at(2), "stream") || strings.HasPrefix(q["playsessionid"], "aadl")) {
			http.Error(w, "скачивание запрещено", 403)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range")
	}
	switch s[0] {
	case "me":
		a.me(w, r, s, u, i)
		return
	case "catalog":
		a.catalog(w, r, s, q, u)
		return
	case "party":
		if !u.canParty() {
			http.Error(w, "совместный просмотр отключён администратором", 403)
			return
		}
		a.party(w, r, s, q, u)
		return
	case "edit":
		if edit() {
			a.editor(w, r, strings.ReplaceAll(at(1), "-", ""))
		}
		return
	case "am":
		if admin() {
			a.admin(w, r, s, q, u)
		}
		return
	case "system":
		if get && at(1) == "info" {
			a.st.mu.RLock()
			c := a.st.d.Config
			a.st.mu.RUnlock()
			writeJSON(w, M{"ServerName": c.ServerName, "Version": "10.10.7", "Id": c.ServerID})
			return
		}
	case "quickconnect":
		a.quick(w, r, at(1), q, u)
		return
	case "sessions":
		switch {
		case post && at(1) == "logout":
			a.st.change(false, func(d *Data) { delete(d.Tokens, tokenKey(i.token)) })
			ok()
			return
		case post && at(1) == "playing":
			a.report(w, r, at(2), u, i)
			return
		case post:
			ok()
			return
		case get:
			writeJSON(w, []any{})
			return
		}
	case "userviews":
		a.views(w, u)
		return
	case "persons":
		if get && at(1) == "" {
			a.persons(w, q, u)
			return
		}
	case "genres", "studios", "musicgenres":
		if get {
			a.facets(w, s[0], u)
			return
		}
	case "shows":
		writeJSON(w, M{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
		return
	case "library":
		if post && at(1) == "refresh" {
			if admin() {
				a.sc.start(true)
				ok()
			}
			return
		}
		if get && (at(1) == "mediafolders" || at(1) == "virtualfolders") {
			a.views(w, u)
			return
		}
	case "userfavoriteitems", "userplayeditems":
		if at(1) != "" && (post || r.Method == "DELETE") {
			a.mark(w, r, uid, at(1), s[0] == "userfavoriteitems", post)
			return
		}
	case "users":
		switch {
		case get && at(1) == "":
			if !admin() {
				return
			}
			a.st.mu.RLock()
			var l []User
			for _, x := range a.st.d.Users {
				l = append(l, *x)
			}
			a.st.mu.RUnlock()
			out := []M{}
			for k := range l {
				out = append(out, a.userDto(&l[k]))
			}
			writeJSON(w, out)
			return
		case get && (at(1) == "me" || len(s) == 2):
			a.st.mu.RLock()
			x := a.st.d.Users[uid]
			var c User
			if x != nil {
				c = *x
			}
			a.st.mu.RUnlock()
			if x == nil {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, a.userDto(&c))
			return
		case get && at(2) == "views":
			a.views(w, u)
			return
		case get && at(2) == "items" && at(3) == "resume":
			q["filters"], q["includeitemtypes"] = "IsResumable", "Movie"
			q["sortby"], q["sortorder"] = "DatePlayed", "Descending"
			a.items(w, q, uid, u)
			return
		case get && at(2) == "items" && at(3) == "":
			a.items(w, q, uid, u)
			return
		case get && at(2) == "items":
			a.one(w, r, at(3), uid, u)
			return
		case (at(2) == "favoriteitems" || at(2) == "playeditems") && at(3) != "" && (post || r.Method == "DELETE"):
			a.mark(w, r, uid, at(3), at(2) == "favoriteitems", post)
			return
		}
	case "items":
		id := strings.ReplaceAll(at(1), "-", "")
		switch {
		case get && id == "":
			a.items(w, q, uid, u)
			return
		case get && at(2) == "":
			a.one(w, r, id, uid, u)
			return
		case post && at(2) == "playbackinfo":
			a.playback(w, r, id)
			return
		case get && at(2) == "playbackinfo":
			a.playback(w, r, id)
			return
		case get && (at(2) == "download" || at(2) == "file" || at(2) == "zip"):
			if !u.canLoad() {
				http.Error(w, "скачивание запрещено", 403)
				return
			}
			if at(2) == "zip" {
				a.zipMovie(w, r, id)
				return
			}
			a.file(w, r, id, at(2) == "download")
			return
		case post && at(2) == "refresh":
			if admin() {
				a.sc.start(true)
				ok()
			}
			return
		case post && at(2) == "":
			if edit() {
				a.edit(w, r, id)
			}
			return
		case at(2) == "images" && (post || r.Method == "DELETE"):
			if edit() {
				a.setImage(w, r, id, at(3), post)
			}
			return
		}
	case "videos":
		id := strings.ReplaceAll(at(1), "-", "")
		switch {
		case r.Method == "DELETE" && id == "activeencodings":
			a.hls.closeBy(q["playsessionid"], q["deviceid"])
			ok()
			return
		case get && (at(2) == "stream" || strings.HasPrefix(at(2), "stream.")):
			a.file(w, r, id, false)
			return
		case get && (at(2) == "master.m3u8" || at(2) == "main.m3u8"):
			a.m3u8(w, r, id, at(2) == "master.m3u8", q, i, u)
			return
		case get && strings.HasPrefix(at(2), "audio_") && strings.HasSuffix(at(2), ".m3u8"):
			a.audioM3U8(w, r, id, atoi(strings.TrimSuffix(strings.TrimPrefix(at(2), "audio_"), ".m3u8")), q, i, u)
			return
		case get && at(2) == "hls1":
			n, err := strconv.Atoi(strings.TrimSuffix(at(4), ".ts"))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			if strings.HasPrefix(at(3), "audio_") {
				a.audioSegment(w, r, id, atoi(strings.TrimPrefix(at(3), "audio_")), n, q, i, u)
				return
			}
			a.segment(w, r, id, n, q, i, u)
			return
		}
	}
	http.NotFound(w, r)
}

type adminKey struct{}

// other — страница основного сервера управляет дополнительным: /srv/<id>/…
func (a *App) other(w http.ResponseWriter, r *http.Request, p string) {
	s := strings.SplitN(p, "/", 3)
	if len(s) < 3 {
		http.NotFound(w, r)
		return
	}
	t := a.mgr.app(strings.ToLower(s[1]))
	if t == nil {
		http.Error(w, "Этот сервер сейчас не работает", 404)
		return
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path, r2.URL.RawPath = "/"+s[2], ""
	if low := strings.ToLower(s[2]); !(r.Method == "GET" && (strings.HasPrefix(low, "items/") && strings.Contains(low, "/images/") || strings.HasPrefix(low, "catalog/image/"))) {
		q := map[string]string{"api_key": r.URL.Query().Get("api_key")} // видео: ключ в адресе
		u := a.userOf(readAuth(r, q).token)
		if u == nil {
			http.Error(w, "unauthorized", 401)
			return
		}
		if !u.Admin {
			http.Error(w, "нужны права администратора", 403)
			return
		}
		r2 = r2.WithContext(context.WithValue(r.Context(), adminKey{}, u))
	}
	t.ServeHTTP(w, r2)
}

// ---------- Каталог ----------

func (a *App) views(w http.ResponseWriter, u *User) {
	a.st.mu.RLock()
	out := []M{}
	for _, l := range a.st.d.Config.Libraries {
		if !u.sees(&Movie{LibID: l.ID}) {
			continue
		}
		out = append(out, M{"Id": l.ID, "Name": l.Name, "Type": "CollectionFolder", "CollectionType": "movies", "IsFolder": true, "ServerId": a.st.d.Config.ServerID,
			"ImageTags": M{}, "BackdropImageTags": []string{}})
	}
	a.st.mu.RUnlock()
	writeJSON(w, M{"Items": out, "TotalRecordCount": len(out), "StartIndex": 0})
}

func searchNorm(s string) string {
	var b strings.Builder
	sp := false
	for _, c := range strings.ToLower(strings.ReplaceAll(strings.ToLower(s), "ё", "е")) {
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c > 127 && !strings.ContainsRune("«»–—…„“”’", c) {
			if sp && b.Len() > 0 {
				b.WriteByte(' ')
			}
			sp = false
			b.WriteRune(c)
		} else if c != '\'' {
			sp = true
		}
	}
	return b.String()
}

func sortTitle(m *Meta) string {
	if m.SortTitle != "" {
		return norm(m.SortTitle)
	}
	return norm(m.Title)
}

// naturalLess: «Фильм 2» раньше, чем «Фильм 10»
func naturalCmp(a, b string) int {
	for a != "" && b != "" {
		if isD(a[0]) && isD(b[0]) {
			x, y := digits(a), digits(b)
			nx, ny := strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")
			if len(nx) != len(ny) {
				return len(nx) - len(ny)
			}
			if nx != ny {
				return strings.Compare(nx, ny)
			}
			a, b = a[len(x):], b[len(y):]
			continue
		}
		if a[0] != b[0] {
			return int(a[0]) - int(b[0])
		}
		a, b = a[1:], b[1:]
	}
	return len(a) - len(b)
}
func isD(c byte) bool { return c >= '0' && c <= '9' }
func digits(s string) string {
	i := 0
	for i < len(s) && isD(s[i]) {
		i++
	}
	return s[:i]
}

type row struct {
	m  *Movie
	mt Meta
	ud UserData
	r  int
}

func (a *App) items(w http.ResponseWriter, q map[string]string, uid string, u *User) {
	set := func(k, sep string) map[string]bool {
		if q[k] == "" {
			return nil
		}
		o := map[string]bool{}
		for _, v := range strings.Split(q[k], sep) {
			o[norm(v)] = true
		}
		return o
	}
	start, _ := strconv.Atoi(q["startindex"])
	limit, _ := strconv.Atoi(q["limit"])
	if start < 0 {
		start = 0
	}
	full := q["ids"] != "" || q["fields"] != ""
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	types := set("includeitemtypes", ",")
	out := []M{}
	if types["boxset"] {
		list := a.boxsets(u)
		total := len(list)
		for i, s := range list {
			if i >= start && (limit <= 0 || len(out) < limit) {
				out = append(out, s)
			}
		}
		if !types["movie"] {
			writeJSON(w, M{"Items": out, "TotalRecordCount": total, "StartIndex": start})
			return
		}
	}
	if types["person"] && !types["movie"] {
		a.personsLocked(w, q, u)
		return
	}
	if ids := set("ids", ","); ids != nil {
		for _, raw := range strings.Split(q["ids"], ",") {
			id := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "-", "")
			if m := a.st.d.Movies[id]; m != nil {
				if u.sees(m) {
					out = append(out, a.movieDto(m, uid, full))
				}
			} else if p := a.personDto(id); p != nil {
				out = append(out, p)
			} else {
				for _, s := range a.boxsets(u) {
					if s["Id"] == id {
						out = append(out, s)
					}
				}
			}
		}
		writeJSON(w, M{"Items": out, "TotalRecordCount": len(out), "StartIndex": 0})
		return
	}
	if types != nil && !types["movie"] && !types["video"] {
		writeJSON(w, M{"Items": out, "TotalRecordCount": 0, "StartIndex": 0})
		return
	}
	genres, years, filters, people := set("genres", "|"), set("years", ","), set("filters", ","), set("personids", ",")
	if people == nil {
		people = set("person", "|")
		for k := range people {
			people[personID(k)] = true
		}
	}
	parent := strings.ReplaceAll(strings.ToLower(q["parentid"]), "-", "")
	isLib := false
	for _, l := range a.st.d.Config.Libraries {
		isLib = isLib || l.ID == parent
	}
	term := searchNorm(q["searchterm"])
	var rows []row
	for _, m := range a.st.d.Movies {
		if !u.sees(m) {
			continue
		}
		x := row{m: m, mt: m.meta(), ud: a.st.d.UD[uid][m.ID]}
		if m.Link != nil && m.Link.Hide && !filters["isresumable"] && !filters["isfavorite"] {
			continue
		}
		if parent != "" {
			if isLib && m.LibID != parent {
				continue
			}
			if !isLib {
				in := false
				for _, s := range m.sets() {
					in = in || setID(s) == parent
				}
				if !in {
					continue
				}
			}
		}
		if genres != nil {
			in := false
			for _, g := range x.mt.Genres {
				in = in || genres[norm(g)]
			}
			if !in {
				continue
			}
		}
		if years != nil && !years[strconv.Itoa(x.mt.Year)] {
			continue
		}
		if people != nil {
			in := false
			for _, p := range x.mt.People {
				in = in || people[personID(p.Name)]
			}
			if !in {
				continue
			}
		}
		if term != "" && !strings.Contains(searchNorm(x.mt.Title), term) && !strings.Contains(searchNorm(x.mt.OrigTitle), term) {
			continue
		}
		if filters["isfavorite"] && !x.ud.Fav || filters["isplayed"] && !x.ud.Played || filters["isunplayed"] && x.ud.Played || filters["isresumable"] && x.ud.Pos <= 0 {
			continue
		}
		x.r = rand.Int()
		rows = append(rows, x)
	}
	sorts := strings.Split(strings.ToLower(q["sortby"]), ",")
	orders := strings.Split(strings.ToLower(q["sortorder"]), ",")
	sort.Slice(rows, func(i, j int) bool {
		x, y := &rows[i], &rows[j]
		for k, s := range sorts {
			c := 0
			switch s {
			case "datecreated", "datelastcontentadded":
				c = cmpTime(x.m.Added, y.m.Added)
			case "productionyear":
				c = x.mt.Year - y.mt.Year
			case "premieredate":
				c = strings.Compare(x.mt.Premiered, y.mt.Premiered)
			case "dateplayed":
				c = cmpTime(x.ud.LastPlay, y.ud.LastPlay)
			case "communityrating":
				c = int(x.mt.Rating*100) - int(y.mt.Rating*100)
			case "runtime":
				c = int(runtimeOf(x.m, &x.mt) - runtimeOf(y.m, &y.mt))
			case "random":
				c = x.r - y.r
				if x.r > y.r {
					c = 1
				} else if x.r < y.r {
					c = -1
				}
			case "sortname", "name":
				c = naturalCmp(sortTitle(&x.mt), sortTitle(&y.mt))
			}
			if c != 0 {
				o := orders[len(orders)-1]
				if k < len(orders) {
					o = orders[k]
				}
				if o == "descending" {
					return c > 0
				}
				return c < 0
			}
		}
		return x.m.ID < y.m.ID
	})
	total := len(rows)
	if start > total {
		start = total
	}
	rows = rows[start:]
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	for _, x := range rows {
		out = append(out, a.movieDto(x.m, uid, full))
	}
	writeJSON(w, M{"Items": out, "TotalRecordCount": total, "StartIndex": start})
}

func cmpTime(a, b time.Time) int {
	if a.Before(b) {
		return -1
	} else if b.Before(a) {
		return 1
	}
	return 0
}

func runtimeOf(m *Movie, mt *Meta) float64 {
	if m.Probe != nil && m.Probe.Duration > 0 {
		return m.Probe.Duration
	}
	return float64(mt.Runtime) * 60
}

func nn(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

func refs(l []string, kind string) []M {
	o := []M{}
	for _, s := range l {
		o = append(o, M{"Name": s, "Id": hashID(kind + ":" + norm(s))})
	}
	return o
}

func (a *App) personTag(name string) (string, string, bool) {
	id := personID(name)
	if p := a.st.people[id]; p != nil && p.Photo.Path != "" {
		return id, p.Photo.Sig, true
	}
	if p := a.st.d.People[id]; p != nil && p.Image != nil {
		return id, p.Image.Sig, true
	}
	return id, "", false
}

// movieDto — карточка фильма (под замком на чтение)
func (a *App) movieDto(m *Movie, uid string, full bool) M {
	mt := m.meta()
	ud := a.st.d.UD[uid][m.ID]
	run := runtimeOf(m, &mt)
	tags, back := M{}, []string{}
	for _, t := range []string{"Primary", "BoxRear", "Disc", "Thumb"} {
		if i, ok := m.image(t); ok {
			tags[t] = i.Sig
		}
	}
	if im, ok := a.st.d.Posters[m.cat()]; ok && tags["Primary"] == nil {
		tags["Primary"] = im.Sig
	}
	if i, ok := m.image("Backdrop"); ok {
		back = append(back, i.Sig)
	}
	u := M{"PlaybackPositionTicks": ud.Pos, "Played": ud.Played, "IsFavorite": ud.Fav, "PlayCount": ud.Count, "Key": m.ID, "ItemId": m.ID}
	if !ud.LastPlay.IsZero() {
		u["LastPlayedDate"] = iso(ud.LastPlay)
	}
	if ud.Pos > 0 && run > 0 {
		u["PlayedPercentage"] = float64(ud.Pos) / ticks / run * 100
	}
	r := M{"Id": m.ID, "Name": mt.Title, "ServerId": a.st.d.Config.ServerID, "Type": "Movie", "MediaType": "Video", "VideoType": "VideoFile", "LocationType": "FileSystem", "IsFolder": false,
		"ImageTags": tags, "BackdropImageTags": back, "UserData": u, "PrimaryImageAspectRatio": 0.6667}
	if run > 0 {
		r["RunTimeTicks"] = int64(run * ticks)
	}
	if mt.Year > 0 {
		r["ProductionYear"] = mt.Year
	}
	if mt.Premiered != "" {
		r["PremiereDate"] = mt.Premiered + "T00:00:00.0000000Z"
	}
	if mt.Rating > 0 {
		r["CommunityRating"] = mt.Rating
	}
	if mt.MPAA != "" {
		r["OfficialRating"] = mt.MPAA
	}
	if !full {
		return r
	}
	r["Genres"], r["ProductionLocations"], r["Overview"] = nn(mt.Genres), nn(mt.Countries), mt.Plot
	r["OriginalTitle"], r["SortName"], r["DateCreated"], r["Path"], r["Tags"] = mt.OrigTitle, sortTitle(&mt), iso(m.Added), m.Path, nn(mt.Tags)
	r["Studios"], r["GenreItems"], r["LockData"] = refs(mt.Studios, "studio"), refs(mt.Genres, "genre"), m.Lock
	tl := []string{}
	if m.missing() {
		tl = append(tl, "⚠ Файл временно недоступен")
	}
	if mt.Tagline != "" {
		tl = append(tl, mt.Tagline)
	}
	r["Taglines"] = tl
	ids := mt.IDs
	if ids == nil {
		ids = map[string]string{}
	}
	r["ProviderIds"] = ids
	tr := []M{}
	for _, t := range mt.Trailers {
		tr = append(tr, M{"Url": t, "Name": "Трейлер"})
	}
	r["RemoteTrailers"] = tr
	pp := []M{}
	for _, p := range mt.People {
		id, tag, ok := a.personTag(p.Name)
		x := M{"Id": id, "Name": p.Name, "Role": p.Role, "Type": p.Type}
		if ok {
			x["PrimaryImageTag"] = tag
		}
		pp = append(pp, x)
	}
	r["People"] = pp
	ch := []M{}
	if m.Probe != nil {
		for i, c := range m.Probe.Chapters {
			n := c.Name
			if n == "" {
				n = fmt.Sprintf("Сцена %d", i+1)
			}
			x := M{"StartPositionTicks": int64(c.Start * ticks), "Name": n}
			if t := m.sceneTag(i); t != "" {
				x["ImageTag"] = t
			}
			ch = append(ch, x)
		}
	}
	r["Chapters"] = ch
	src := a.source(m)
	r["MediaSources"], r["MediaStreams"], r["Container"] = []M{src}, src["MediaStreams"], src["Container"]
	return r
}

func (a *App) source(m *Movie) M {
	mt := m.meta()
	st := []M{}
	s := M{"Id": m.ID, "Name": strings.TrimSuffix(m.fileName(), filepath.Ext(m.fileName())), "Path": m.Path, "Protocol": "File", "Type": "Default", "Container": strings.TrimPrefix(strings.ToLower(filepath.Ext(m.Path)), "."),
		"Size": m.Size, "SupportsDirectPlay": true, "SupportsDirectStream": true, "SupportsTranscoding": true, "IsRemote": false, "RequiresOpening": false, "VideoType": "VideoFile"}
	if run := runtimeOf(m, &mt); run > 0 {
		s["RunTimeTicks"] = int64(run * ticks)
	}
	if m.Probe != nil {
		s["Bitrate"] = m.Probe.BitRate
		for _, x := range m.Probe.Streams {
			t := strings.ToUpper(x.Type[:1]) + x.Type[1:]
			var d []string
			if x.Title != "" {
				d = append(d, x.Title)
			}
			if x.Lang != "" && x.Lang != "und" {
				d = append(d, strings.ToUpper(x.Lang[:1])+x.Lang[1:])
			}
			if x.Type == "video" {
				d = append(d, fmt.Sprintf("%dp", x.Height))
			}
			d = append(d, strings.ToUpper(x.Codec))
			if x.Chs > 0 {
				d = append(d, map[int]string{1: "моно", 2: "стерео", 6: "5.1", 8: "7.1"}[x.Chs])
			}
			v := M{"Index": x.Index, "Type": t, "Codec": x.Codec, "Language": x.Lang, "Title": x.Title, "DisplayTitle": strings.Trim(strings.Join(d, " · "), " ·"), "IsDefault": x.Default,
				"IsExternal": false, "BitRate": x.BitRate, "Profile": x.Profile}
			if x.Type == "video" {
				v["Width"], v["Height"] = x.Width, x.Height
			} else if x.Type == "audio" {
				v["Channels"] = x.Chs
			}
			st = append(st, v)
		}
	}
	s["MediaStreams"] = st
	if m.Link != nil {
		s["Container"], s["IsRemote"] = strings.TrimPrefix(m.Link.Ext, "."), true
		if m.Link.Ext == ".m3u8" { // поток смотрят только кусками
			s["SupportsDirectPlay"], s["SupportsDirectStream"] = false, false
		}
		s["Name"] = m.Link.Label
	}
	return s
}

func (a *App) boxsets(u *User) []M {
	type bs struct {
		name  string
		added time.Time
		movie *Movie
		n     int
	}
	m := map[string]*bs{}
	for _, x := range a.st.d.Movies {
		if !u.sees(x) {
			continue
		}
		for _, s := range x.sets() {
			b := m[setID(s)]
			if b == nil {
				b = &bs{name: s}
				m[setID(s)] = b
			}
			b.n++
			if x.Added.After(b.added) {
				b.added = x.Added
			}
			if _, ok := x.image("Primary"); ok && (b.movie == nil || x.ID < b.movie.ID) {
				b.movie = x
			}
		}
	}
	out := []M{}
	for id, b := range m {
		t := M{}
		if b.movie != nil {
			i, _ := b.movie.image("Primary")
			t["Primary"] = i.Sig
		}
		out = append(out, M{"Id": id, "Name": b.name, "Type": "BoxSet", "IsFolder": true, "ChildCount": b.n, "ImageTags": t, "BackdropImageTags": []string{}, "DateCreated": iso(b.added)})
	}
	sort.Slice(out, func(i, j int) bool {
		return naturalCmp(norm(out[i]["Name"].(string)), norm(out[j]["Name"].(string))) < 0
	})
	return out
}

func (a *App) personDto(id string) M {
	i, x := a.st.people[id], a.st.d.People[id]
	if i == nil && x == nil {
		return nil
	}
	r := M{"Id": id, "Type": "Person", "ServerId": a.st.d.Config.ServerID, "ImageTags": M{}, "BackdropImageTags": []string{}, "Overview": "", "ProductionLocations": []string{}, "ProviderIds": M{}, "Tags": []string{}, "Genres": []string{}, "LockData": false}
	if x != nil {
		r["Name"], r["Overview"], r["ProductionLocations"], r["Tags"], r["LockData"] = x.Name, x.Overview, nn(x.Places), nn(x.Tags), x.Lock
		if x.IDs != nil {
			r["ProviderIds"] = x.IDs
		}
		if x.Birth != "" {
			r["PremiereDate"] = x.Birth + "T00:00:00.0000000Z"
		}
		if x.Death != "" {
			r["EndDate"] = x.Death + "T00:00:00.0000000Z"
		}
	}
	if i != nil {
		r["Name"], r["MovieCount"] = i.Name, len(i.Movies)
	}
	if _, tag, ok := a.personTag(r["Name"].(string)); ok {
		r["ImageTags"] = M{"Primary": tag}
	}
	return r
}

func (a *App) persons(w http.ResponseWriter, q map[string]string, u *User) {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	a.personsLocked(w, q, u)
}

func (a *App) personsLocked(w http.ResponseWriter, q map[string]string, u *User) {
	term := searchNorm(q["searchterm"])
	types := strings.Split(strings.ToLower(q["persontypes"]), ",")
	var ids []string
	for id, p := range a.st.people {
		if !a.seesPerson(p, u) {
			continue
		}
		if term != "" && !strings.Contains(searchNorm(p.Name), term) {
			continue
		}
		if types[0] != "" {
			in := false
			for t := range p.Types {
				in = in || contains(types, strings.ToLower(t))
			}
			if !in {
				continue
			}
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return norm(a.st.people[ids[i]].Name) < norm(a.st.people[ids[j]].Name) })
	total := len(ids)
	if st, _ := strconv.Atoi(q["startindex"]); st > 0 {
		if st > len(ids) {
			st = len(ids)
		}
		ids = ids[st:]
	}
	if n, _ := strconv.Atoi(q["limit"]); n > 0 && n < len(ids) {
		ids = ids[:n]
	}
	out := []M{}
	for _, id := range ids {
		out = append(out, a.personDto(id))
	}
	writeJSON(w, M{"Items": out, "TotalRecordCount": total, "StartIndex": 0})
}

// seesPerson — есть ли у человека хоть один фильм в разрешённых разделах (под замком)
func (a *App) seesPerson(p *personInfo, u *User) bool {
	if u.Admin || u.Libs == nil {
		return true
	}
	for id := range p.Movies {
		if m := a.st.d.Movies[id]; m != nil && u.sees(m) {
			return true
		}
	}
	return false
}

func (a *App) facets(w http.ResponseWriter, kind string, u *User) {
	a.st.mu.RLock()
	var l []string
	for _, m := range a.st.d.Movies {
		if !u.sees(m) {
			continue
		}
		mt := m.meta()
		if kind == "studios" {
			l = append(l, mt.Studios...)
		} else if kind == "genres" {
			l = append(l, mt.Genres...)
		}
	}
	a.st.mu.RUnlock()
	l = uniq(l)
	sort.Slice(l, func(i, j int) bool { return norm(l[i]) < norm(l[j]) })
	writeJSON(w, M{"Items": refs(l, strings.TrimSuffix(kind, "s")), "TotalRecordCount": len(l), "StartIndex": 0})
}

func (a *App) one(w http.ResponseWriter, r *http.Request, id, uid string, u *User) {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	id = strings.ReplaceAll(id, "-", "")
	if m := a.st.d.Movies[id]; m != nil && u.sees(m) {
		writeJSON(w, a.movieDto(m, uid, true))
	} else if p := a.personDto(id); p != nil {
		writeJSON(w, p)
	} else {
		for _, s := range a.boxsets(u) {
			if s["Id"] == id {
				writeJSON(w, s)
				return
			}
		}
		http.NotFound(w, r)
	}
}

// ---------- Отметки и просмотр ----------

func (a *App) setUD(uid, id string, f func(*UserData)) (UserData, bool) {
	var u UserData
	ok := false
	a.st.change(false, func(d *Data) {
		if d.Movies[id] == nil || d.Users[uid] == nil {
			return
		}
		if d.UD[uid] == nil {
			d.UD[uid] = map[string]UserData{}
		}
		u = d.UD[uid][id]
		f(&u)
		d.UD[uid][id] = u
		ok = true
	})
	return u, ok
}

func (a *App) mark(w http.ResponseWriter, r *http.Request, uid, id string, fav, on bool) {
	u, ok := a.setUD(uid, strings.ReplaceAll(id, "-", ""), func(u *UserData) {
		if fav {
			u.Fav = on
			return
		}
		u.Played, u.Pos = on, 0
		if on {
			u.Count++
			u.LastPlay = time.Now()
		} else {
			u.Count = 0
		}
	})
	if !ok {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, M{"PlaybackPositionTicks": u.Pos, "Played": u.Played, "IsFavorite": u.Fav, "PlayCount": u.Count})
}

func (a *App) report(w http.ResponseWriter, r *http.Request, kind string, u *User, i authInfo) {
	var b struct {
		ItemId, PlaySessionId string
		PositionTicks         int64
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&b) == nil && b.ItemId != "" {
		m, ok := a.snap(strings.ReplaceAll(strings.ToLower(b.ItemId), "-", ""))
		if ok {
			mt := m.meta()
			run := runtimeOf(&m, &mt) * ticks
			a.setUD(u.ID, m.ID, func(x *UserData) {
				x.LastPlay = time.Now()
				if kind == "" {
					x.Count++
					return
				}
				if b.PositionTicks <= 0 {
					return
				}
				pct := 50.0
				if run > 0 {
					pct = float64(b.PositionTicks) / run * 100
				}
				switch { // как в Jellyfin: до 5 % — не начат, после 90 % — просмотрен
				case pct < 5:
					if kind == "stopped" {
						x.Pos = 0
					}
				case pct > 90:
					x.Played, x.Pos = true, 0
				default:
					x.Pos = b.PositionTicks
				}
			})
		}
	}
	if kind == "stopped" {
		a.hls.closeBy(b.PlaySessionId, "")
	}
	w.WriteHeader(http.StatusNoContent)
}

// reachable проверяет файл прямо сейчас; если он вернулся, пометка снимается сама
func (a *App) reachable(m *Movie) bool {
	if m.Link != nil {
		return true
	}
	fi, err := retryRead(func() (os.FileInfo, error) { return os.Stat(m.Path) })
	if err != nil || fi.IsDir() {
		return false
	}
	if m.missing() {
		a.st.change(false, func(d *Data) {
			if x := d.Movies[m.ID]; x != nil {
				x.MissingSince = time.Time{}
			}
		})
	}
	return true
}

func (a *App) playback(w http.ResponseWriter, r *http.Request, id string) {
	m, ok := a.snap(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !a.reachable(&m) {
		http.Error(w, "файл временно недоступен", http.StatusNotFound)
		return
	}
	a.waitProbe(&m, 25*time.Second)
	a.st.mu.RLock()
	src := a.source(&m)
	a.st.mu.RUnlock()
	writeJSON(w, M{"MediaSources": []M{src}, "PlaySessionId": newID()})
}

// waitProbe дочитывает сведения о файле, если до него ещё не дошла очередь
func (a *App) waitProbe(m *Movie, d time.Duration) {
	if m.Probe != nil {
		return
	}
	done := make(chan struct{})
	go func() { a.probeMovie(m.ID); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
	if x, ok := a.snap(m.ID); ok {
		*m = x
	}
}

var mimes = map[string]string{".mkv": "video/x-matroska", ".webm": "video/webm", ".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".avi": "video/x-msvideo",
	".wmv": "video/x-ms-wmv", ".ts": "video/mp2t", ".m2ts": "video/mp2t", ".mpg": "video/mpeg", ".mpeg": "video/mpeg", ".flv": "video/x-flv"}

func (a *App) file(w http.ResponseWriter, r *http.Request, id string, attach bool) {
	m, ok := a.snap(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !a.reachable(&m) {
		http.Error(w, "файл временно недоступен", http.StatusNotFound)
		return
	}
	if m.Link != nil {
		a.remote(w, r, &m, attach)
		return
	}
	f, err := retryRead(func() (*os.File, error) { return os.Open(m.Path) })
	if err != nil {
		http.Error(w, "файл временно недоступен", http.StatusNotFound)
		return
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		http.Error(w, "файл временно недоступен", http.StatusNotFound)
		return
	}
	c := newCloudFile(m.Path, f, fi.Size())
	defer c.Close()
	defer func() { c.report(m.meta().Title) }()
	a.direct.Add(1)
	defer a.direct.Add(-1)
	t := mimes[strings.ToLower(filepath.Ext(m.Path))]
	if t == "" {
		t = "application/octet-stream"
	}
	w.Header().Set("Content-Type", t)
	w.Header().Set("ETag", fmt.Sprintf(`"%d-%d"`, fi.Size(), fi.ModTime().Unix()))
	if attach {
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(m.fileName()))
	}
	http.ServeContent(w, r, "", fi.ModTime(), c)
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func (a *App) hlsFor(w http.ResponseWriter, r *http.Request, id string, q map[string]string, i authInfo, u *User) *hlsSession {
	m, ok := a.snap(id)
	if !ok {
		http.NotFound(w, r)
		return nil
	}
	if m.Probe == nil {
		a.waitProbe(&m, 60*time.Second)
	}
	if m.Probe == nil || m.Probe.video() == nil {
		http.Error(w, "файл ещё не прочитан, попробуйте позже", http.StatusServiceUnavailable)
		return nil
	}
	codec := m.Probe.video().Codec
	o := hlsOpt{maxW: atoi(q["maxwidth"]), maxH: atoi(q["maxheight"]), vbr: atoi(q["videobitrate"]), abr: atoi(q["audiobitrate"]), channels: atoi(q["maxaudiochannels"])}
	if o.channels < 1 || o.channels > 8 {
		o.channels = 2
	}
	o.segLen = float64(atoi(q["segmentlength"]))
	o.trans = q["allowvideostreamcopy"] != "true" || codec != "h264" && codec != "hevc"
	if o.trans && !u.canTrans() {
		http.Error(w, "смена качества отключена администратором", 403)
		return nil
	}
	if o.segLen < 2 || o.segLen > 20 {
		o.segLen = 4
	}
	if !o.trans {
		o = hlsOpt{segLen: 4, channels: o.channels}
	}
	// Выбранная в плеере звуковая дорожка (AudioStreamIndex). Входит в ключ сессии,
	// поэтому при смене дорожки запускается новый поток, а не отдаётся старый.
	o.aidx = -1
	if v := q["audiostreamindex"]; v != "" {
		o.aidx = atoi(v)
	}
	o.noaudio = q["noaudio"] == "1" // video-only вариант при нескольких аудиодорожках
	s, err := a.hls.session(id, &m, q["playsessionid"], i.deviceID, o)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return nil
	}
	return s
}

func (a *App) m3u8(w http.ResponseWriter, r *http.Request, id string, master bool, q map[string]string, i authInfo, u *User) {
	if q["playsessionid"] == "" { // куски должны попасть в ту же сессию
		q["playsessionid"] = "d" + hashID(i.deviceID + i.token)[:16]
	}
	s := a.hlsFor(w, r, id, q, i, u)
	if s == nil {
		return
	}
	v := url.Values{}
	for k, x := range q {
		v.Set(k, x)
	}
	v.Set("api_key", i.token)
	v.Set("deviceid", i.deviceID)
	query := v.Encode()
	out := ""
	if master {
		br := s.probe.BitRate
		vs := s.probe.video()
		wd, ht := vs.Width, vs.Height
		if s.opt.trans {
			br = s.opt.vbr + 200000
			if s.opt.maxH > 0 && ht > s.opt.maxH {
				wd, ht = wd*s.opt.maxH/ht, s.opt.maxH
			}
		}
		if br < 100000 {
			br = 5000000
		}
		// Один поток: видео + ОДНА звуковая дорожка вместе. Для облака на Telegram это
		// единственный рабочий вариант — одно последовательное чтение, без вторго потока
		// и перемоток. Выбор дорожки — перезапросом с AudioStreamIndex (поток перезапустится).
		out = fmt.Sprintf("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d,RESOLUTION=%dx%d\nmain.m3u8?%s\n", br, br, wd, ht, query)
	} else {
		out = s.playlist(query)
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, out)
}

// audioM3U8 отдаёт плейлист отдельной звуковой дорожки k.
func (a *App) audioM3U8(w http.ResponseWriter, r *http.Request, id string, k int, q map[string]string, i authInfo, u *User) {
	if q["playsessionid"] == "" {
		q["playsessionid"] = "d" + hashID(i.deviceID + i.token)[:16]
	}
	s := a.hlsFor(w, r, id, q, i, u)
	if s == nil {
		return
	}
	if k < 0 || k >= len(s.probe.audios(-1)) {
		http.NotFound(w, r)
		return
	}
	v := url.Values{}
	for kk, x := range q {
		v.Set(kk, x)
	}
	v.Set("api_key", i.token)
	v.Set("deviceid", i.deviceID)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, s.audioPlaylistText(k, v.Encode()))
}

// audioSegment отдаёт один кусок звуковой дорожки k (перекодированный в AAC).
func (a *App) audioSegment(w http.ResponseWriter, r *http.Request, id string, k, n int, q map[string]string, i authInfo, u *User) {
	s := a.hlsFor(w, r, id, q, i, u)
	if s == nil {
		return
	}
	auds := s.probe.audios(-1)
	if k < 0 || k >= len(auds) || n < 0 || n+1 >= len(s.seg) {
		http.NotFound(w, r)
		return
	}
	out := filepath.Join(s.dir, fmt.Sprintf("aud_%d_%d.ts", k, n))
	next := filepath.Join(s.dir, fmt.Sprintf("aud_%d_%d.ts", k, n+1))
	// Запускаем последовательный проход дорожки (один раз) и ждём, пока нужный кусок
	// будет ДОПИСАН: либо начался следующий кусок, либо его размер перестал расти.
	s.startAudioPass(k, auds[k])
	deadline := time.Now().Add(40 * time.Second)
	var lastSize int64 = -1
	for {
		fi, err := os.Stat(out)
		if err == nil {
			if _, e2 := os.Stat(next); e2 == nil {
				break
			}
			if fi.Size() > 0 && fi.Size() == lastSize {
				break
			}
			lastSize = fi.Size()
		}
		if r.Context().Err() != nil {
			return
		}
		if time.Now().After(deadline) {
			http.Error(w, "звуковая дорожка готовится, повторите", http.StatusServiceUnavailable)
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	fh, err := os.Open(out)
	if err != nil {
		http.Error(w, "кусок удалён, повторите", http.StatusServiceUnavailable)
		return
	}
	defer fh.Close()
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", time.Time{}, fh)
}

func (a *App) segment(w http.ResponseWriter, r *http.Request, id string, n int, q map[string]string, i authInfo, u *User) {
	s := a.hlsFor(w, r, id, q, i, u)
	if s == nil {
		return
	}
	f, err := s.get(r.Context(), n)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		code := http.StatusServiceUnavailable
		if os.IsNotExist(err) {
			code = http.StatusNotFound
		}
		logf("Кусок %d не готов: %v (%s)", n, err, s.title)
		http.Error(w, err.Error(), code)
		return
	}
	fh, err := os.Open(f)
	if err != nil {
		http.Error(w, "кусок удалён, повторите", http.StatusServiceUnavailable)
		return
	}
	defer fh.Close()
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", time.Time{}, fh)
}

// ---------- Картинки и правка ----------

var imgTypes = map[string]string{"primary": "Primary", "backdrop": "Backdrop", "boxrear": "BoxRear", "disc": "Disc", "thumb": "Thumb"}

func (a *App) image(w http.ResponseWriter, r *http.Request, id, typ, idx string, q map[string]string) {
	t := imgTypes[typ]
	id = strings.ReplaceAll(id, "-", "")
	var im Img
	ok := false
	a.st.mu.RLock()
	if m := a.st.d.Movies[id]; m != nil && typ == "chapter" {
		n, err := strconv.Atoi(idx)
		if err == nil && n >= 0 && m.sceneTag(n) != "" {
			im, ok = Img{a.scenePath(id, n), m.sceneTag(n)}, true
		}
	} else if m != nil {
		im, ok = m.image(t)
		if !ok && t == "Primary" {
			im, ok = a.st.d.Posters[m.cat()]
		}
	} else if t == "Primary" {
		if p := a.st.people[id]; p != nil && p.Photo.Path != "" {
			im, ok = p.Photo, true
		} else if p := a.st.d.People[id]; p != nil && p.Image != nil {
			im, ok = *p.Image, true
		} else if p == nil {
			var best *Movie
			for _, x := range a.st.d.Movies {
				for _, s := range x.sets() {
					if _, has := x.image("Primary"); has && setID(s) == id && (best == nil || x.ID < best.ID) {
						best = x
					}
				}
			}
			if best != nil {
				im, ok = best.image("Primary")
			}
		}
	}
	a.st.mu.RUnlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	// Размеры округляем до шага 20, чтобы чужими запросами нельзя было забить диск
	size := func(a, b string) int {
		n := atoi(q[a])
		if n <= 0 {
			n = atoi(q[b])
		}
		if n <= 0 || n > 4000 {
			return 0
		}
		return (n + 19) / 20 * 20
	}
	a.serveImage(w, r, im, size("maxwidth", "fillwidth"), size("maxheight", "fillheight"))
}

func (a *App) setImage(w http.ResponseWriter, r *http.Request, id, typ string, put bool) {
	t := imgTypes[typ]
	if t == "" {
		http.NotFound(w, r)
		return
	}
	var im Img
	a.st.mu.RLock()
	isM, isP := a.st.d.Movies[id] != nil, a.st.people[id] != nil || a.st.d.People[id] != nil
	a.st.mu.RUnlock()
	if !isM && !(isP && t == "Primary") {
		http.NotFound(w, r)
		return
	}
	if put {
		b, err := readUpload(r.Body)
		if err == nil {
			if isM {
				im, err = a.saveImage("images", id+"-"+t, b)
			} else {
				im, err = a.saveImage("people", id, b)
			}
		}
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
	}
	a.st.change(true, func(d *Data) {
		if m := d.Movies[id]; m != nil {
			n := map[string]Img{}
			for k, v := range m.Uploaded {
				n[k] = v
			}
			if put {
				n[t] = im
			} else {
				delete(n, t)
			}
			m.Uploaded = n
			return
		}
		p := a.personFor(d, id)
		if put {
			p.Image = &im
		} else {
			p.Image = nil
		}
	})
	_ = a.st.save()
	w.WriteHeader(http.StatusNoContent)
}

// personFor — карточка человека для правки (под замком)
func (a *App) personFor(d *Data, id string) *Person {
	p := d.People[id]
	if p == nil {
		p = &Person{}
		if i := a.st.people[id]; i != nil {
			p.Name = i.Name
		}
		d.People[id] = p
	}
	return p
}

func (a *App) edit(w http.ResponseWriter, r *http.Request, id string) {
	var b map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&b); err != nil {
		http.Error(w, "bad json", 400)
		return
	}
	low := map[string]json.RawMessage{}
	for k, v := range b {
		low[strings.ToLower(k)] = v
	}
	str := func(k string, dst *string) {
		if v, ok := low[k]; ok {
			var s *string
			if json.Unmarshal(v, &s) == nil {
				*dst = ""
				if s != nil {
					*dst = strings.TrimSpace(*s)
				}
			}
		}
	}
	date := func(k string, dst *string) {
		s := *dst
		str(k, &s)
		if len(s) > 10 {
			s = s[:10]
		}
		*dst = s
	}
	list := func(k string, dst *[]string) {
		if v, ok := low[k]; ok {
			var l []string
			if json.Unmarshal(v, &l) == nil {
				if l = uniq(l); len(l) > 0 || len(*dst) > 0 {
					*dst = l
				}
			}
		}
	}
	ids := func(dst *map[string]string) {
		if v, ok := low["providerids"]; ok {
			var l map[string]string
			if json.Unmarshal(v, &l) == nil && (len(l) > 0 || len(*dst) > 0) {
				*dst = l
			}
		}
	}
	lock := func(dst *bool) {
		if v, ok := low["lockdata"]; ok {
			_ = json.Unmarshal(v, dst)
		}
	}
	found := true
	a.st.change(true, func(d *Data) {
		if m := d.Movies[id]; m != nil {
			was := m.meta()
			n := was
			title := n.Title
			str("name", &title)
			if title != "" {
				n.Title = title
			}
			str("originaltitle", &n.OrigTitle)
			str("overview", &n.Plot)
			str("officialrating", &n.MPAA)
			date("premieredate", &n.Premiered)
			if v, ok := low["productionyear"]; ok {
				_ = json.Unmarshal(v, &n.Year)
			}
			if v, ok := low["communityrating"]; ok {
				_ = json.Unmarshal(v, &n.Rating)
			}
			list("genres", &n.Genres)
			list("tags", &n.Tags)
			list("productionlocations", &n.Countries)
			ids(&n.IDs)
			if v, ok := low["studios"]; ok {
				var l []struct{ Name string }
				if json.Unmarshal(v, &l) == nil {
					var o []string
					for _, x := range l {
						o = append(o, x.Name)
					}
					if o = uniq(o); len(o) > 0 || len(n.Studios) > 0 {
						n.Studios = o
					}
				}
			}
			if v, ok := low["people"]; ok {
				var l []Actor
				if json.Unmarshal(v, &l) == nil {
					var o []Actor
					for _, x := range l {
						if x.Type == "" {
							x.Type = "Actor"
						}
						if strings.TrimSpace(x.Name) != "" {
							o = append(o, x)
						}
					}
					if len(o) > 0 || len(n.People) > 0 {
						n.People = o
					}
				}
			}
			lock(&m.Lock)
			if !reflect.DeepEqual(was, n) {
				m.Edit = &n
			}
			return
		}
		if a.st.people[id] == nil && d.People[id] == nil {
			found = false
			return
		}
		p := a.personFor(d, id)
		str("overview", &p.Overview)
		date("premieredate", &p.Birth)
		date("enddate", &p.Death)
		list("productionlocations", &p.Places)
		list("tags", &p.Tags)
		ids(&p.IDs)
		lock(&p.Lock)
	})
	if !found {
		http.NotFound(w, r)
		return
	}
	_ = a.st.save()
	w.WriteHeader(http.StatusNoContent)
}
