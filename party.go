package main

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Совместный просмотр: пауза и перемотка у одного — у всех. Если у кого-то подгружается, остальные ждут.

type partyMember struct {
	name  string
	uid   string
	last  time.Time
	buf   bool
	since time.Time
}

type party struct {
	id, name, item string
	play, run      bool // чего хотят и что есть с учётом ожидания
	pos            float64
	at             time.Time
	v              int
	members        map[string]*partyMember
	ch             chan struct{}
}

type parties struct {
	mu sync.Mutex
	m  map[string]*party
}

func (p *party) cur() float64 {
	if p.run {
		return p.pos + time.Since(p.at).Seconds()
	}
	return p.pos
}

// update пересчитывает состояние и будит всех, кто ждёт (под замком)
func (p *party) update() {
	run := p.play
	for _, m := range p.members {
		if m.buf && time.Since(m.since) < 40*time.Second { // дольше не ждём
			run = false
		}
	}
	if run != p.run {
		p.pos = p.cur()
		p.at = time.Now()
		p.run = run
	}
	p.v++
	close(p.ch)
	p.ch = make(chan struct{})
}

func (s *parties) clean() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.m {
		ch := false
		for k, m := range p.members {
			if time.Since(m.last) > 60*time.Second {
				delete(p.members, k)
				ch = true
			} else if m.buf && time.Since(m.since) > 40*time.Second && p.play && !p.run {
				ch = true
			}
		}
		if len(p.members) == 0 {
			delete(s.m, id)
		}
		if ch {
			p.update()
		}
	}
}

func (a *App) party(w http.ResponseWriter, r *http.Request, s []string, q map[string]string, u *User) {
	ps := &a.pt
	at := func(n int) string {
		if n < len(s) {
			return s[n]
		}
		return ""
	}
	var b struct {
		ItemId, M        string
		Pos              *float64
		Play, Buf, Leave *bool
	}
	if r.Method == "POST" {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
	}
	title := func(id string) (string, bool) {
		m, ok := a.snap(id)
		if !ok || !u.sees(&m) {
			return "", false
		}
		return m.meta().Title, true
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.m == nil {
		ps.m = map[string]*party{}
	}
	if at(1) == "" {
		if r.Method == "GET" {
			out := []M{}
			for _, p := range ps.m {
				if t, ok := title(p.item); ok {
					out = append(out, M{"Id": p.id, "Name": p.name, "ItemId": p.item, "ItemName": t, "Members": p.names(false)})
				}
			}
			sort.Slice(out, func(i, j int) bool { return out[i]["Id"].(string) < out[j]["Id"].(string) })
			writeJSON(w, out)
			return
		}
		if _, ok := title(b.ItemId); !ok {
			http.NotFound(w, r)
			return
		}
		if len(ps.m) >= 50 {
			http.Error(w, "слишком много комнат", 429)
			return
		}
		p := &party{id: newID()[:12], name: u.Name, item: b.ItemId, play: true, at: time.Now(), members: map[string]*partyMember{}, ch: make(chan struct{})}
		if b.Pos != nil && *b.Pos > 0 {
			p.pos = *b.Pos
		}
		k := newID()
		p.members[k] = &partyMember{name: u.Name, uid: u.ID, last: time.Now(), buf: true, since: time.Now()}
		ps.m[p.id] = p
		logf("Совместный просмотр: %s", u.Name)
		writeJSON(w, M{"Id": p.id, "M": k})
		return
	}
	p := ps.m[at(1)]
	if p == nil {
		http.Error(w, "Этот совместный просмотр уже закончился", 404)
		return
	}
	if _, ok := title(p.item); !ok {
		http.Error(w, "Этот фильм вам недоступен", 403)
		return
	}
	if r.Method == "POST" && at(2) == "join" {
		if len(p.members) >= 30 {
			http.Error(w, "слишком много участников", 429)
			return
		}
		k := newID()
		p.members[k] = &partyMember{name: u.Name, uid: u.ID, last: time.Now(), buf: true, since: time.Now()}
		p.update()
		writeJSON(w, M{"Id": p.id, "M": k, "ItemId": p.item, "Pos": p.cur()})
		return
	}
	key := b.M
	if r.Method == "GET" {
		key = q["m"]
	}
	me := p.members[key]
	if me == nil || me.uid != u.ID {
		http.Error(w, "вы не в этой комнате", 410)
		return
	}
	me.last = time.Now()
	if r.Method == "POST" {
		if b.Leave != nil && *b.Leave {
			delete(p.members, key)
			if len(p.members) == 0 {
				delete(ps.m, p.id)
			}
		}
		if b.Pos != nil && *b.Pos >= 0 {
			p.pos, p.at = *b.Pos, time.Now()
		}
		if b.Play != nil {
			p.pos, p.at = p.cur(), time.Now()
			p.play = *b.Play
		}
		if b.Buf != nil {
			if *b.Buf && !me.buf {
				me.since = time.Now()
			}
			me.buf = *b.Buf
		}
		p.update()
		w.WriteHeader(204)
		return
	}
	// Ждём изменений до 20 секунд
	v, _ := strconv.Atoi(q["v"])
	if v == p.v {
		ch := p.ch
		ps.mu.Unlock()
		select {
		case <-ch:
		case <-r.Context().Done():
		case <-a.quit:
		case <-time.After(20 * time.Second):
		}
		ps.mu.Lock()
		me.last = time.Now()
	}
	writeJSON(w, M{"V": p.v, "Play": p.play, "Run": p.run, "Pos": p.cur(), "Members": p.names(false), "Waiting": p.names(true)})
}

func (p *party) names(wait bool) []string {
	o := []string{}
	for _, m := range p.members {
		if !wait || m.buf {
			o = append(o, m.name)
		}
	}
	sort.Strings(o)
	return o
}
