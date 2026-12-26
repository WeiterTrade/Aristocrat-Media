package main

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type Library struct {
	ID    string
	Name  string
	Paths []string
}

type Config struct {
	ServerName      string
	ServerID        string
	Libraries       []Library
	KeepMissingDays int // через сколько дней убирать пропавшие фильмы; 0 — никогда
	ScanMinutes     int
	MaxTranscodes   int
	NoWatch         bool     // не следить за папками
	NoNotify        bool     // без уведомлений о новых фильмах
	NoScenes        bool     // не делать картинки сцен
	Sources         []Source // другие медиасерверы
	Catalog         bool     // показывать каталог фильмов
	OldServer       string   // старый Jellyfin: проверка паролей перенесённых пользователей
}

type Actor struct {
	Name, Role, Type string
}

// Meta — описание фильма (из NFO или после правки)
type Meta struct {
	Title, OrigTitle, SortTitle, Plot, Tagline string
	Year                                       int
	Premiered                                  string
	Rating                                     float64
	MPAA                                       string
	Runtime                                    int
	Genres, Countries, Studios, Tags, Sets     []string
	People                                     []Actor
	Trailers                                   []string
	IDs                                        map[string]string
}

type Img struct{ Path, Sig string }

type Stream struct {
	Index              int
	Type, Codec, Lang  string
	Title, Profile     string
	Width, Height, Chs int
	Default            bool
	BitRate            int
}

type Chapter struct {
	Start float64
	Name  string
}

type Probe struct {
	Duration float64
	BitRate  int
	Streams  []Stream
	Chapters []Chapter
}

type Movie struct {
	ID, LibID, Root, Path string
	Size, MTime           int64
	Added                 time.Time
	MissingSince          time.Time
	NfoPath, NfoSig       string
	Nfo                   *Meta
	Edit                  *Meta // правка через программу; действует, пока NFO не изменили
	Lock                  bool
	Images                map[string]Img // файлы рядом с видео
	Uploaded              map[string]Img // загружено через программу
	Fallback              map[string]Img // перенесено из Jellyfin
	ActorPhotos           map[string]Img // имя файла в .actors (нижний регистр, без расширения)
	ActorsSig             string
	ExtraSets             []string
	Imported              *Meta
	Probe                 *Probe
	ProbeSig, ProbeErr    string
	ProbeTries            int
	Scenes                []bool
	ScenesSig             string
	Link                  *Link `json:",omitempty"` // видео по ссылке, а не файл
}

func (m *Movie) cat() int32 {
	if m.Link == nil {
		return 0
	}
	return m.Link.Cat
}

func (m *Movie) sig() string      { return fmt.Sprintf("%d-%d", m.Size, m.MTime) }
func (m *Movie) missing() bool    { return !m.MissingSince.IsZero() }
func (m *Movie) fileName() string { return baseName(m.Path) }

func baseName(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	return p[strings.LastIndexByte(p, '/')+1:]
}

// meta — что показывать: правка → NFO → данные из Jellyfin → имя файла
func (m *Movie) meta() Meta {
	var r Meta
	switch {
	case m.Edit != nil:
		r = *m.Edit
	case m.Nfo != nil:
		r = *m.Nfo
	case m.Imported != nil:
		r = *m.Imported
	}
	if x := m.Imported; x != nil && m.Edit == nil && m.Nfo != nil {
		// Чего нет в NFO, берём из перенесённого
		if r.Plot == "" {
			r.Plot = x.Plot
		}
		if len(r.People) == 0 {
			r.People = x.People
		}
		if len(r.Genres) == 0 {
			r.Genres = x.Genres
		}
		if len(r.Countries) == 0 {
			r.Countries = x.Countries
		}
		if r.Rating == 0 {
			r.Rating = x.Rating
		}
	}
	if r.Title == "" {
		t, y := titleFromPath(m.Path)
		r.Title = t
		if r.Year == 0 {
			r.Year = y
		}
	}
	if r.Year == 0 && len(r.Premiered) >= 4 {
		fmt.Sscanf(r.Premiered[:4], "%d", &r.Year)
	}
	return r
}

func (m *Movie) image(t string) (Img, bool) {
	for _, src := range []map[string]Img{m.Uploaded, m.Images, m.Fallback} {
		if i, ok := src[t]; ok {
			return i, true
		}
	}
	return Img{}, false
}

func (m *Movie) sets() []string {
	return uniq(append(append([]string{}, m.meta().Sets...), m.ExtraSets...))
}

type Person struct {
	Name, Overview, Birth, Death string
	Places, Tags                 []string
	IDs                          map[string]string
	Image                        *Img
	Lock                         bool
}

type UserData struct {
	Pos      int64 // тики
	Played   bool
	Fav      bool
	Count    int
	LastPlay time.Time
}

type User struct {
	ID, Name, Pass          string
	Admin, Disabled, NoLoad bool
	Libs                    []string // разрешённые разделы; nil — все
	NoPlay, NoTrans         bool
	NoParty, NoPass, Edit   bool
	Prefs                   map[string]string
	Avatar                  *Img
	OldID                   string // ID в старом Jellyfin, если отличается
	Legacy                  bool   // пароль пока проверяется на старом Jellyfin
}

type Token struct {
	UserID, Device, DeviceID, Client string
	Last                             time.Time
}

// Pending — сведения о фильме, которого в новой библиотеке ещё нет (перенос, повторное добавление)
type Pending struct {
	File, Title string
	Year        int
	Added       time.Time
	Meta        *Meta
	Edit        *Meta
	NfoSig      string
	Sets        []string
	Images      map[string]Img
	Uploaded    map[string]Img
	Data        map[string]UserData
}

type Data struct {
	Version int
	Config  Config
	Movies  map[string]*Movie
	People  map[string]*Person
	Users   map[string]*User
	Tokens  map[string]*Token // sha256(токен)
	UD      map[string]map[string]UserData
	Pending map[string]*Pending
	Posters map[int32]Img `json:",omitempty"` // свои постеры записей каталога
}

type personInfo struct {
	ID, Name string
	Movies   map[string]bool
	Types    map[string]bool
	Photo    Img
}

type Store struct {
	mu     sync.RWMutex
	d      Data
	dir    string
	dirty  bool
	people map[string]*personInfo
	saveMu sync.Mutex
	closed bool
}

func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func hashID(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

func personID(name string) string { return hashID("person:" + norm(name)) }
func setID(name string) string    { return hashID("set:" + norm(name)) }
func norm(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(strings.ToLower(s), "ё", "е")), " ")
}

func pathKey(p string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

func openStore(dir string) (*Store, error) {
	s := &Store{dir: dir}
	for _, d := range []string{dir, filepath.Join(dir, "images"), filepath.Join(dir, "people"), filepath.Join(dir, "cache"), filepath.Join(dir, "index")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	main := filepath.Join(dir, "db.json")
	found := false
	var lastErr error
	for _, f := range []string{main, main + ".bak"} {
		b, err := os.ReadFile(f)
		if os.IsNotExist(err) {
			continue
		}
		found = true
		if err == nil {
			var d Data
			if err = json.Unmarshal(b, &d); err == nil {
				s.d = d
				lastErr = nil
				break
			}
		}
		lastErr = err
	}
	if found && lastErr != nil {
		// Не начинаем с пустой базы поверх испорченной
		return nil, fmt.Errorf("файл базы повреждён (%s): %v", main, lastErr)
	}
	d := &s.d
	if d.Config.ServerID == "" {
		d.Config = Config{ServerName: "Aristocrat Media", ServerID: newID(), KeepMissingDays: 30, ScanMinutes: 30, MaxTranscodes: 1}
		s.dirty = true
	}
	if d.Movies == nil {
		d.Movies = map[string]*Movie{}
	}
	if d.People == nil {
		d.People = map[string]*Person{}
	}
	if d.Users == nil {
		d.Users = map[string]*User{}
	}
	if d.Tokens == nil {
		d.Tokens = map[string]*Token{}
	}
	if d.UD == nil {
		d.UD = map[string]map[string]UserData{}
	}
	if d.Pending == nil {
		d.Pending = map[string]*Pending{}
	}
	s.reindex()
	return s, nil
}

// save пишет базу через временный файл: обрыв питания не портит старую копию
func (s *Store) save() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if s.closed {
		return nil
	}
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	s.d.Version = 1
	b, err := json.Marshal(&s.d)
	s.dirty = false
	s.mu.Unlock()
	if err == nil {
		main := filepath.Join(s.dir, "db.json")
		var f *os.File
		if f, err = os.Create(main + ".tmp"); err == nil {
			_, err = f.Write(b)
			if e := f.Sync(); err == nil {
				err = e
			}
			if e := f.Close(); err == nil {
				err = e
			}
			if err == nil {
				_ = os.Remove(main + ".bak")
				_ = os.Rename(main, main+".bak")
				err = os.Rename(main+".tmp", main)
			}
		}
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	}
	return err
}

// close сохраняет базу в последний раз
func (s *Store) close() error {
	err := s.save()
	s.saveMu.Lock()
	s.closed = true
	s.saveMu.Unlock()
	return err
}

// change — правка базы под замком; reindex=true, если менялись фильмы
func (s *Store) change(reindex bool, f func(d *Data)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.d)
	s.dirty = true
	if reindex {
		s.reindex()
	}
}

func actorKey(name string) string {
	r := strings.Map(func(c rune) rune {
		if strings.ContainsRune("<>:\"/\\|?*", c) || c == ' ' || c < 32 {
			return '_'
		}
		return c
	}, strings.TrimSpace(name))
	return strings.ToLower(strings.TrimRight(r, "."))
}

func (s *Store) reindex() {
	idx := map[string]*personInfo{}
	for _, m := range s.d.Movies {
		for _, a := range m.meta().People {
			id := personID(a.Name)
			p := idx[id]
			if p == nil {
				p = &personInfo{ID: id, Name: a.Name, Movies: map[string]bool{}, Types: map[string]bool{}}
				idx[id] = p
			}
			p.Movies[m.ID] = true
			p.Types[a.Type] = true
			if ph, ok := m.ActorPhotos[actorKey(a.Name)]; ok && (p.Photo.Path == "" || ph.Path < p.Photo.Path) {
				p.Photo = ph
			}
		}
	}
	for id, p := range idx {
		if x := s.d.People[id]; x != nil && x.Image != nil {
			p.Photo = *x.Image
		}
	}
	s.people = idx
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if k := norm(v); v != "" && !seen[k] {
			seen[k] = true
			out = append(out, v)
		}
	}
	return out
}
