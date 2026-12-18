package main

import (
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Автоотслеживание. Система сама сообщает об изменениях в папках; облачные диски делают это не всегда
// (например, файл загрузили с другого компьютера), поэтому списки файлов ещё и быстро сверяются.

const (
	quietFor = 8 * time.Second  // столько тишины ждём после последнего изменения
	waitMax  = 90 * time.Second // но не дольше этого
	pollMin  = 2 * time.Minute
	pollMax  = 20 * time.Minute
)

// watched — имя, ради которого стоит сканировать; папки приходят без расширения
func watched(name string) bool {
	l := strings.ToLower(baseName(name))
	e := filepath.Ext(l)
	return e == "" || strings.HasPrefix(l, ".") && l != ".ds_store" || videoExt[e] || e == ".nfo" || contains(picExt, e) || len(e) > 5 || strings.Contains(e, " ")
}

func (s *Scanner) poke() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evLast = time.Now()
	if s.evFirst.IsZero() {
		s.evFirst = s.evLast
	}
}

// evReady — пора ли сканировать (под замком)
func (s *Scanner) evReady(now time.Time) bool {
	if !s.later.IsZero() && now.After(s.later) {
		return true
	}
	return !s.evFirst.IsZero() && (now.Sub(s.evLast) >= quietFor || now.Sub(s.evFirst) >= waitMax)
}

func (s *Scanner) watchLoop() {
	type root struct {
		stop chan struct{}
		done chan struct{}
	}
	act := map[string]*root{}
	retry := map[string]time.Time{}
	told := map[string]bool{}
	defer func() {
		for _, r := range act {
			close(r.stop)
		}
	}()
	s.a.every(time.Second, func() {
		st := s.a.st
		want := map[string]bool{}
		st.mu.RLock()
		on := !st.d.Config.NoWatch
		if on {
			for _, l := range st.d.Config.Libraries {
				for _, p := range l.Paths {
					want[filepath.Clean(p)] = true
				}
			}
		}
		st.mu.RUnlock()
		now := time.Now()
		for p, r := range act {
			select {
			case <-r.done: // диск отключили или он не умеет сообщать об изменениях
				delete(act, p)
				retry[p] = now.Add(time.Minute)
				continue
			default:
			}
			if !want[p] {
				close(r.stop)
				delete(act, p)
			}
		}
		for p := range want {
			if act[p] != nil || now.Before(retry[p]) {
				continue
			}
			r := &root{make(chan struct{}), make(chan struct{})}
			act[p] = r
			go func(p string, first bool) {
				defer close(r.done)
				if err := watchDir(p, r.stop, s.poke); err != nil && first {
					logf("Папка не сообщает об изменениях, буду сверять список файлов: %s (%v)", p, err)
				}
			}(p, !told[p])
			told[p] = true
		}
		s.mu.Lock()
		run := s.st.Running
		ready := !run && s.evReady(now)
		if ready {
			s.evFirst, s.later = time.Time{}, time.Time{}
		}
		poll := on && !run && !ready && !s.polling && s.print != 0 && now.After(s.nextPoll)
		if poll {
			s.polling = true
		}
		s.mu.Unlock()
		if ready {
			s.start(false)
		} else if poll {
			go s.poll()
		}
	})
}

// poll сверяет список файлов с прошлым сканированием. Чем медленнее диск, тем реже.
func (s *Scanner) poll() {
	t := time.Now()
	p, ok := s.look()
	d := time.Since(t) * 30
	if d < pollMin {
		d = pollMin
	} else if d > pollMax {
		d = pollMax
	}
	s.mu.Lock()
	s.polling = false
	s.nextPoll = time.Now().Add(d)
	diff := ok && p != s.print && !s.st.Running
	s.mu.Unlock()
	if diff {
		s.start(false)
	}
}

// look — отпечаток списка файлов во всех папках; ok=false, если прочиталось не всё
func (s *Scanner) look() (uint64, bool) {
	st := s.a.st
	st.mu.RLock()
	libs := append([]Library{}, st.d.Config.Libraries...)
	st.mu.RUnlock()
	h := fnv.New64a()
	failed := map[string]bool{}
	for _, l := range libs {
		for _, r := range l.Paths {
			s.walkQuiet(filepath.Clean(r), 0, failed, func(d *dirFiles) { d.print(h) })
		}
	}
	return h.Sum64(), len(failed) == 0 && !s.a.stopped()
}

func (d *dirFiles) print(w io.Writer) {
	fmt.Fprintf(w, "\n%s|", d.path)
	var l []string
	for _, n := range d.files {
		if e := strings.ToLower(filepath.Ext(n)); videoExt[e] || e == ".nfo" || contains(picExt, e) {
			l = append(l, n)
		}
	}
	sort.Strings(l)
	for _, n := range l {
		if fi, err := d.info[n].Info(); err == nil {
			fmt.Fprintf(w, "%s|%d|%d|", n, fi.Size(), fi.ModTime().Unix())
		}
	}
}

// ---------- Новости ----------

type news struct {
	ID   int64  `json:"id"`
	Srv  string `json:"srv"`
	Text string `json:"text"`
}

func newsText(added, fixed []string) string {
	one := func(l []string, single, many string) string {
		switch n := len(l); {
		case n == 0:
			return ""
		case n == 1:
			return single + l[0]
		case n <= 3:
			return many + fmt.Sprint(n) + " (" + strings.Join(l, ", ") + ")"
		default:
			return many + fmt.Sprint(n)
		}
	}
	a, b := one(added, "Добавлен фильм: ", "Добавлено фильмов: "), one(fixed, "Обновлено описание: ", "Обновлено описаний: ")
	if a != "" && b != "" {
		return a + "\n" + b
	}
	return a + b
}

// tell показывает уведомление у часов и передаёт его открытой странице
func (m *Manager) tell(a *App, text string) {
	a.st.mu.RLock()
	name, off := a.st.d.Config.ServerName, a.st.d.Config.NoNotify
	a.st.mu.RUnlock()
	if off {
		return
	}
	m.newsMu.Lock()
	id := time.Now().UnixNano() / 1e6
	if n := len(m.news); n > 0 && m.news[n-1].ID >= id {
		id = m.news[n-1].ID + 1
	}
	if m.news = append(m.news, news{id, a.id, text}); len(m.news) > 50 {
		m.news = append([]news{}, m.news[10:]...)
	}
	m.newsMu.Unlock()
	trayTell(name, text)
}

func (m *Manager) newsAfter(id int64) M {
	m.newsMu.Lock()
	defer m.newsMu.Unlock()
	l := []news{}
	last := id
	for _, n := range m.news {
		if n.ID > id {
			l = append(l, n)
			last = n.ID
		}
	}
	if id == 0 { // страницу только что открыли: старое не показываем
		l = []news{}
	}
	return M{"last": last, "news": l}
}

// fresh — в файл писали только что: копирование, возможно, ещё идёт
func fresh(p string) bool {
	fi, err := os.Stat(p)
	if err != nil {
		return false
	}
	d := time.Since(fi.ModTime())
	return d > -time.Minute && d < 10*time.Second
}
