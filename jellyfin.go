package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Перенос из старого Jellyfin. Он только читается — в нём ничего не меняется.

type jf struct{ base, token, uid string }

var jfHTTP = &http.Client{Timeout: 5 * time.Minute}

func newJF(u string) *jf {
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	if u != "" && !strings.Contains(u, "://") {
		u = "http://" + u
	}
	return &jf{base: u}
}

func (j *jf) do(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	r, err := http.NewRequest(method, j.base+path, rd)
	if err != nil {
		return err
	}
	h := `MediaBrowser Client="Aristocrat Media", Device="Server", DeviceId="aristocrat-media", Version="1.0"`
	if j.token != "" {
		h += `, Token="` + j.token + `"`
	}
	r.Header.Set("Authorization", h)
	r.Header.Set("X-Emby-Authorization", h)
	r.Header.Set("Content-Type", "application/json")
	res, err := jfHTTP.Do(r)
	if err != nil {
		return fmt.Errorf("старый сервер не отвечает: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode == 401 {
		return fmt.Errorf("неверный логин или пароль")
	}
	if res.StatusCode >= 300 {
		return fmt.Errorf("старый сервер ответил: %s", res.Status)
	}
	if b, ok := out.(*[]byte); ok {
		*b, err = io.ReadAll(io.LimitReader(res.Body, 64<<20))
		return err
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func (j *jf) login(name, pass string) error {
	var r struct {
		AccessToken string
		User        struct{ Id string }
	}
	if err := j.do("POST", "/Users/AuthenticateByName", M{"Username": name, "Pw": pass}, &r); err != nil {
		return err
	}
	if r.AccessToken == "" {
		return fmt.Errorf("старый сервер не выдал доступ")
	}
	j.token, j.uid = r.AccessToken, r.User.Id
	return nil
}

func (j *jf) logout() { _ = j.do("POST", "/Sessions/Logout", nil, nil) }

type ImportStatus struct {
	Running bool
	Step    string
	Error   string
	Result  string
}

type importer struct {
	mu sync.Mutex
	st ImportStatus
}

func (i *importer) get() ImportStatus           { i.mu.Lock(); defer i.mu.Unlock(); return i.st }
func (i *importer) set(f func(s *ImportStatus)) { i.mu.Lock(); f(&i.st); i.mu.Unlock() }

type jfItem struct {
	Id, Name, OriginalTitle, Overview, Path, PremiereDate, EndDate, OfficialRating, DateCreated string
	ProductionYear                                                                              int
	CommunityRating                                                                             float64
	Genres, ProductionLocations, Tags, Taglines                                                 []string
	Studios                                                                                     []struct{ Name string }
	People                                                                                      []Actor
	ProviderIds                                                                                 map[string]string
	ImageTags                                                                                   map[string]string
	BackdropImageTags                                                                           []string
	RemoteTrailers                                                                              []struct{ Url string }
	UserData                                                                                    struct {
		PlaybackPositionTicks int64
		Played, IsFavorite    bool
		PlayCount             int
		LastPlayedDate        string
	}
}

func day(s string) string {
	if len(s) >= 10 && s[:4] != "0001" {
		return s[:10]
	}
	return ""
}

func jtime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	if t.Year() < 1980 {
		return time.Time{}
	}
	return t
}

func (a *App) startImport(server, name, pass string) error {
	a.imp.mu.Lock()
	defer a.imp.mu.Unlock()
	if a.imp.st.Running {
		return fmt.Errorf("перенос уже идёт")
	}
	j := newJF(server)
	if j.base == "" {
		return fmt.Errorf("укажите адрес старого сервера")
	}
	a.imp.st = ImportStatus{Running: true, Step: "Вхожу на старый сервер"}
	go func() {
		res, err := a.runImport(j, name, pass)
		a.imp.set(func(s *ImportStatus) {
			s.Running, s.Step, s.Result = false, "", res
			if err != nil {
				s.Error = err.Error()
				logf("Перенос: ошибка: %v", err)
			} else {
				logf("Перенос: %s", res)
			}
		})
	}()
	return nil
}

func (a *App) runImport(j *jf, name, pass string) (string, error) {
	step := func(f string, v ...any) { a.imp.set(func(s *ImportStatus) { s.Step = fmt.Sprintf(f, v...) }) }
	if err := j.login(name, pass); err != nil {
		return "", err
	}
	defer j.logout()

	// 1. Всё читаем, ничего не меняя: при ошибке база останется прежней
	step("Читаю пользователей")
	var users []struct {
		Id, Name string
		Policy   struct {
			IsAdministrator, IsDisabled bool
			EnableContentDownloading    *bool
		}
	}
	if err := j.do("GET", "/Users", nil, &users); err != nil {
		return "", fmt.Errorf("список пользователей: %v (нужен вход администратора)", err)
	}
	type list struct{ Items []jfItem }
	const fields = "Path,Overview,Genres,ProductionLocations,Tags,Taglines,Studios,People,ProviderIds,OriginalTitle,DateCreated,RemoteTrailers"
	step("Читаю фильмы")
	var movies list
	if err := j.do("GET", "/Users/"+j.uid+"/Items?Recursive=true&IncludeItemTypes=Movie&Fields="+fields, nil, &movies); err != nil {
		return "", fmt.Errorf("список фильмов: %v", err)
	}
	data := map[string]map[string]UserData{} // фильм → пользователь
	for _, u := range users {
		step("Читаю историю: %s", u.Name)
		var l list
		if err := j.do("GET", "/Users/"+u.Id+"/Items?Recursive=true&IncludeItemTypes=Movie&EnableUserData=true&EnableImages=false", nil, &l); err != nil {
			return "", fmt.Errorf("история %s: %v", u.Name, err)
		}
		for _, m := range l.Items {
			d := m.UserData
			if d.PlaybackPositionTicks > 0 || d.Played || d.IsFavorite || d.PlayCount > 0 {
				if data[m.Id] == nil {
					data[m.Id] = map[string]UserData{}
				}
				data[m.Id][u.Id] = UserData{Pos: d.PlaybackPositionTicks, Played: d.Played, Fav: d.IsFavorite, Count: d.PlayCount, LastPlay: jtime(d.LastPlayedDate)}
			}
		}
	}
	step("Читаю подборки")
	sets := map[string][]string{}
	var boxes list
	if err := j.do("GET", "/Users/"+j.uid+"/Items?Recursive=true&IncludeItemTypes=BoxSet", nil, &boxes); err == nil {
		for _, b := range boxes.Items {
			var l list
			if j.do("GET", "/Users/"+j.uid+"/Items?ParentId="+b.Id+"&EnableImages=false", nil, &l) == nil {
				for _, m := range l.Items {
					sets[m.Id] = append(sets[m.Id], b.Name)
				}
			}
		}
	}
	step("Читаю актёров и биографии")
	var people list
	if err := j.do("GET", "/Persons?userId="+j.uid+"&Fields=Overview,PremiereDate,EndDate,ProductionLocations,ProviderIds,Tags", nil, &people); err != nil {
		return "", fmt.Errorf("биографии: %v", err)
	}

	// 2. Пользователи. ID сохраняем прежние, пароль при первом входе проверит старый сервер
	nu := 0
	ids := map[string]string{}
	a.st.change(false, func(d *Data) {
		d.Config.OldServer = j.base
		for _, u := range users {
			id := strings.ReplaceAll(strings.ToLower(u.Id), "-", "")
			for _, x := range d.Users {
				if norm(x.Name) == norm(u.Name) {
					id = x.ID
				}
			}
			ids[u.Id] = id
			if d.Users[id] == nil {
				d.Users[id] = &User{ID: id, Name: u.Name, Admin: u.Policy.IsAdministrator, Disabled: u.Policy.IsDisabled, Legacy: true,
					NoLoad: u.Policy.EnableContentDownloading != nil && !*u.Policy.EnableContentDownloading}
				nu++
			}
		}
	})

	// 3. Актёры
	bios, photos := 0, 0
	for n, p := range people.Items {
		step("Актёры: %d из %d", n+1, len(people.Items))
		if p.Overview == "" && p.ImageTags["Primary"] == "" && day(p.PremiereDate) == "" && len(p.ProductionLocations) == 0 {
			continue
		}
		id := personID(p.Name)
		a.st.mu.RLock()
		x := a.st.d.People[id]
		need := x == nil || x.Image == nil
		a.st.mu.RUnlock()
		var im *Img
		if need && p.ImageTags["Primary"] != "" {
			var b []byte
			if err := j.do("GET", "/Items/"+p.Id+"/Images/Primary?quality=95", nil, &b); err == nil && len(b) > 0 {
				if i, err := a.saveImage("people", id, b); err == nil {
					im = &i
					photos++
				}
			}
		}
		if p.Overview != "" {
			bios++
		}
		a.st.change(false, func(d *Data) {
			x := d.People[id]
			if x == nil {
				x = &Person{Name: p.Name}
				d.People[id] = x
			}
			if x.Overview == "" {
				x.Overview = p.Overview
			}
			if x.Birth == "" {
				x.Birth = day(p.PremiereDate)
			}
			if x.Death == "" {
				x.Death = day(p.EndDate)
			}
			if len(x.Places) == 0 {
				x.Places = p.ProductionLocations
			}
			if len(x.Tags) == 0 {
				x.Tags = p.Tags
			}
			if len(x.IDs) == 0 {
				x.IDs = p.ProviderIds
			}
			if x.Image == nil {
				x.Image = im
			}
		})
	}

	// 4. Фильмы: что уже есть — дополняем сразу, остальное ждёт появления файла
	matched, waiting := 0, 0
	for n, m := range movies.Items {
		step("Фильмы: %d из %d", n+1, len(movies.Items))
		mt := &Meta{Title: m.Name, OrigTitle: m.OriginalTitle, Plot: m.Overview, Year: m.ProductionYear, Premiered: day(m.PremiereDate), Rating: m.CommunityRating, MPAA: m.OfficialRating,
			Genres: m.Genres, Countries: m.ProductionLocations, Tags: m.Tags, People: m.People, IDs: m.ProviderIds}
		if len(m.Taglines) > 0 {
			mt.Tagline = m.Taglines[0]
		}
		for _, s := range m.Studios {
			mt.Studios = append(mt.Studios, s.Name)
		}
		for _, t := range m.RemoteTrailers {
			mt.Trailers = append(mt.Trailers, t.Url)
		}
		p := &Pending{File: baseName(m.Path), Title: m.Name, Year: m.ProductionYear, Added: jtime(m.DateCreated), Meta: mt, Sets: sets[m.Id], Images: map[string]Img{}, Data: map[string]UserData{}}
		for u, d := range data[m.Id] {
			p.Data[ids[u]] = d
		}
		var have Movie
		hit := false
		a.st.mu.RLock()
		for _, x := range a.st.d.Movies {
			xm := x.meta()
			if pathKey(x.Path) == pathKey(m.Path) || strings.EqualFold(x.fileName(), p.File) {
				have, hit = *x, true
				break
			}
			if norm(xm.Title) == norm(m.Name) && xm.Year == m.ProductionYear {
				have, hit = *x, true
			}
		}
		a.st.mu.RUnlock()
		key := hashID("import:" + j.base + m.Id)
		img := func(t, path string) {
			if _, ok := have.image(t); hit && ok {
				return
			}
			var b []byte
			if j.do("GET", "/Items/"+m.Id+"/Images/"+path+"?quality=95&maxWidth=1920", nil, &b) == nil && len(b) > 0 {
				if i, err := a.saveImage("images", key+"-"+t, b); err == nil {
					p.Images[t] = i
				}
			}
		}
		for _, t := range []string{"Primary", "BoxRear", "Disc"} {
			if m.ImageTags[t] != "" {
				img(t, t)
			}
		}
		if len(m.BackdropImageTags) > 0 {
			img("Backdrop", "Backdrop/0")
		}
		a.st.change(false, func(d *Data) {
			if x := d.Movies[have.ID]; hit && x != nil {
				applyPending(d, x, p)
				matched++
				return
			}
			d.Pending[key] = p
			waiting++
		})
	}
	a.st.change(true, func(d *Data) {})
	if err := a.st.save(); err != nil {
		return "", err
	}
	res := fmt.Sprintf("Готово. Новых пользователей: %d, биографий: %d, фото: %d, фильмов дополнено: %d", nu, bios, photos, matched)
	if waiting > 0 {
		res += fmt.Sprintf(". Ждут свой файл: %d — история и описание подставятся сами, когда эти фильмы появятся в библиотеке", waiting)
	}
	return res, nil
}
