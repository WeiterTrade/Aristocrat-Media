package main

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
)

// ---------- Права ----------

// sees — разрешён ли пользователю раздел, в котором лежит фильм
func (u *User) sees(m *Movie) bool {
	return u == nil || u.Admin || u.Libs == nil || m.Link != nil || contains(u.Libs, m.LibID)
}

func (u *User) canEdit() bool  { return u.Admin || u.Edit }
func (u *User) canPlay() bool  { return u.Admin || !u.NoPlay }
func (u *User) canTrans() bool { return u.Admin || !u.NoTrans }
func (u *User) canParty() bool { return u.canPlay() && (u.Admin || !u.NoParty) }
func (u *User) canLoad() bool  { return u.Admin || !u.NoLoad }

// ---------- Личные настройки ----------

func (a *App) me(w http.ResponseWriter, r *http.Request, s []string, u *User, i authInfo) {
	op := r.Method
	if len(s) > 1 {
		op += " " + s[1]
	}
	cur := tokenKey(i.token)
	switch op {
	case "GET":
		type dev struct {
			v    M
			last int64
		}
		var l []dev
		a.st.mu.RLock()
		for k, t := range a.st.d.Tokens {
			if t.UserID == u.ID {
				l = append(l, dev{M{"key": k[:16], "device": t.Device, "client": t.Client, "last": t.Last.Unix(), "current": k == cur}, t.Last.Unix()})
			}
		}
		a.st.mu.RUnlock()
		sort.Slice(l, func(i, j int) bool { return l[i].last > l[j].last })
		d := []M{}
		for _, x := range l {
			d = append(d, x.v)
		}
		p := u.Prefs
		if p == nil {
			p = map[string]string{}
		}
		tag := ""
		if u.Avatar != nil {
			tag = u.Avatar.Sig
		}
		writeJSON(w, M{"id": u.ID, "name": u.Name, "admin": u.Admin, "avatar": tag, "prefs": p, "devices": d,
			"can": M{"play": u.canPlay(), "download": u.canLoad(), "quality": u.canTrans(), "party": u.canParty(), "edit": u.canEdit(), "password": u.Admin || !u.NoPass}})
	case "POST prefs":
		var b map[string]string
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&b) != nil || len(b) > 30 {
			http.Error(w, "bad json", 400)
			return
		}
		a.st.change(false, func(d *Data) {
			if x := d.Users[u.ID]; x != nil {
				n := map[string]string{}
				for k, v := range x.Prefs {
					n[k] = v
				}
				for k, v := range b {
					if len(k) < 30 && len(v) < 100 && len(n) < 60 {
						n[k] = v
					}
				}
				x.Prefs = n
			}
		})
		w.WriteHeader(204)
	case "POST password":
		var b struct{ Old, New string }
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&b)
		if u.NoPass && !u.Admin {
			http.Error(w, "Смену пароля отключил администратор", 403)
			return
		}
		if len([]rune(b.New)) < 6 {
			http.Error(w, "Новый пароль не короче 6 символов", 400)
			return
		}
		k := "pw:" + u.ID
		if a.lim.blocked(k) {
			http.Error(w, "Слишком много попыток, подождите 15 минут", 429)
			return
		}
		passSlots <- struct{}{}
		ok := false
		if u.Legacy {
			a.st.mu.RLock()
			old := a.st.d.Config.OldServer
			a.st.mu.RUnlock()
			if old != "" {
				c := newJF(old)
				if ok = c.login(u.Name, b.Old) == nil; ok {
					c.logout()
				}
			}
		} else {
			ok = checkPass(u.Pass, b.Old)
		}
		h := ""
		if ok {
			h = hashPass(b.New)
		}
		<-passSlots
		if !ok {
			a.lim.fail(k)
			http.Error(w, "Текущий пароль неверный", 400)
			return
		}
		a.st.change(false, func(d *Data) {
			if x := d.Users[u.ID]; x != nil {
				x.Pass, x.Legacy = h, false
				for t, v := range d.Tokens { // на остальных устройствах нужно войти заново
					if v.UserID == u.ID && t != cur {
						delete(d.Tokens, t)
					}
				}
			}
		})
		_ = a.st.save()
		w.WriteHeader(204)
	case "POST avatar", "DELETE avatar":
		var im *Img
		if r.Method == "POST" {
			b, err := readUpload(http.MaxBytesReader(w, r.Body, 20<<20))
			if err == nil {
				var i Img
				i, err = a.saveImage("people", "user-"+u.ID, resize(b, 400, 400))
				im = &i
			}
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
		}
		a.st.change(false, func(d *Data) {
			if x := d.Users[u.ID]; x != nil {
				x.Avatar = im
			}
		})
		w.WriteHeader(204)
	case "DELETE devices":
		if len(s) > 2 && len(s[2]) == 16 {
			a.st.change(false, func(d *Data) {
				for k, t := range d.Tokens {
					if t.UserID == u.ID && strings.HasPrefix(k, s[2]) {
						delete(d.Tokens, k)
					}
				}
			})
		}
		w.WriteHeader(204)
	default:
		http.NotFound(w, r)
	}
}

// ---------- Ручная правка фильма ----------

func (a *App) editor(w http.ResponseWriter, r *http.Request, id string) {
	m, ok := a.snap(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case "GET":
		up := map[string]bool{}
		for k := range m.Uploaded {
			up[k] = true
		}
		mt := m.meta()
		mt.Sets = m.sets()
		writeJSON(w, M{"meta": mt, "lock": m.Lock, "edited": m.Edit != nil, "nfo": m.NfoPath, "uploaded": up})
	case "POST":
		var b struct {
			Meta Meta
			Lock bool
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&b); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		n := b.Meta
		n.Title = strings.TrimSpace(n.Title)
		if n.Title == "" {
			http.Error(w, "Нужно название", 400)
			return
		}
		if n.Premiered != "" && (len(n.Premiered) != 10 || n.Premiered[4] != '-') || n.Year < 0 || n.Year > 2200 || n.Rating < 0 || n.Rating > 10 {
			http.Error(w, "Проверьте дату, год и оценку", 400)
			return
		}
		for _, l := range []*[]string{&n.Genres, &n.Countries, &n.Studios, &n.Tags, &n.Sets, &n.Trailers} {
			*l = uniq(*l)
		}
		var pp []Actor
		for _, p := range n.People {
			if p.Name = strings.TrimSpace(p.Name); p.Name != "" {
				if p.Type != "Director" && p.Type != "Writer" {
					p.Type = "Actor"
				}
				pp = append(pp, p)
			}
		}
		n.People = pp
		a.st.change(true, func(d *Data) {
			if x := d.Movies[id]; x != nil {
				x.Edit, x.Lock, x.ExtraSets = &n, b.Lock, nil
			}
		})
		_ = a.st.save()
		w.WriteHeader(204)
	case "DELETE": // вернуть как в NFO
		a.st.change(true, func(d *Data) {
			if x := d.Movies[id]; x != nil {
				x.Edit, x.Lock = nil, false
			}
		})
		_ = a.st.save()
		w.WriteHeader(204)
	default:
		http.NotFound(w, r)
	}
}
