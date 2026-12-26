package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Картинки сцен делаются в фоне, по одной, и только когда никто не смотрит:
// для каждой читается маленький кусок фильма.

var sceneMu sync.Mutex // одна работа на все серверы программы

func (m *Movie) scenesKey() string {
	n := 0
	if m.Probe != nil {
		n = len(m.Probe.Chapters)
	}
	return fmt.Sprintf("%s-%d", m.sig(), n)
}

func (a *App) scenePath(id string, i int) string {
	return filepath.Join(a.st.dir, "scenes", id, strconv.Itoa(i)+".jpg")
}

func (m *Movie) sceneTag(i int) string {
	if i < len(m.Scenes) && m.Scenes[i] {
		return hashID(m.ScenesSig + strconv.Itoa(i))[:12]
	}
	return ""
}

// watching — сейчас кто-то смотрит или качает
func (a *App) watching() bool {
	apps := []*App{a}
	if a.mgr != nil {
		if l, ok := a.mgr.apps.Load().([]*App); ok {
			apps = l
		}
	}
	for _, x := range apps {
		if x == nil {
			continue
		}
		if x.direct.Load() > 0 {
			return true
		}
		for _, s := range x.hls.list() {
			s.mu.Lock()
			busy := time.Since(s.last) < time.Minute
			s.mu.Unlock()
			if busy {
				return true
			}
		}
	}
	return false
}

// sceneStats — сколько фильмов со сценами готово (под замком на чтение)
func (a *App) sceneStats() (done, total int) {
	for _, m := range a.st.d.Movies {
		if m.Probe != nil && len(m.Probe.Chapters) > 0 {
			total++
			if m.ScenesSig == m.scenesKey() {
				done++
			}
		}
	}
	return
}

func (a *App) scenesLoop() {
	a.every(20*time.Second, func() {
		if a.sc.status().Running || a.watching() {
			return
		}
		a.st.mu.RLock()
		off := a.st.d.Config.NoScenes
		var todo []*Movie
		for _, m := range a.st.d.Movies {
			if m.Link == nil && !m.missing() && m.Probe != nil && m.ProbeSig == m.sig() && len(m.Probe.Chapters) > 0 && m.ScenesSig != m.scenesKey() && time.Since(a.sceneFail[m.ID]) > 6*time.Hour {
				todo = append(todo, m)
			}
		}
		sort.Slice(todo, func(i, j int) bool { return todo[i].Added.After(todo[j].Added) })
		var id string
		if len(todo) > 0 {
			id = todo[0].ID
		}
		a.st.mu.RUnlock()
		if off || id == "" || tool("ffmpeg") == "" {
			return
		}
		a.makeScenes(id)
	})
}

// makeScenes; прерывается, если кто-то начал смотреть, и потом продолжает с того же места
func (a *App) makeScenes(id string) {
	sceneMu.Lock()
	defer sceneMu.Unlock()
	m, ok := a.snap(id)
	if !ok || m.Probe == nil || m.Probe.video() == nil {
		return
	}
	key := m.scenesKey()
	dir := filepath.Dir(a.scenePath(id, 0))
	mark := filepath.Join(dir, "key")
	if b, _ := os.ReadFile(mark); string(b) != key {
		_ = os.RemoveAll(dir)
		if os.MkdirAll(dir, 0o755) != nil || os.WriteFile(mark, []byte(key), 0o644) != nil {
			return
		}
	}
	have := make([]bool, len(m.Probe.Chapters))
	made := 0
	for i, c := range m.Probe.Chapters {
		p := a.scenePath(id, i)
		if exists(p) {
			have[i] = true
			made++
			continue
		}
		if a.stopped() || a.watching() {
			return
		}
		at := c.Start + 3 // сразу на стыке часто чёрный кадр
		if d := m.Probe.Duration; d > 0 && at > d-1 {
			at = c.Start
		}
		if err := grabFrame(m.Path, at, m.Probe.video().Index, p); err != nil {
			if !exists(m.Path) {
				return
			}
			logf("Картинка сцены %d не получилась (%s): %v", i+1, m.meta().Title, err)
			continue
		}
		have[i] = true
		made++
	}
	if made == 0 {
		a.st.mu.Lock()
		a.sceneFail[id] = time.Now()
		a.st.mu.Unlock()
		return
	}
	a.st.change(false, func(d *Data) {
		if x := d.Movies[id]; x != nil && x.scenesKey() == key {
			x.Scenes, x.ScenesSig = have, key
		}
	})
	logf("Картинки сцен готовы: %s (%d)", m.meta().Title, made)
}

func grabFrame(path string, at float64, stream int, out string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tmp := out + ".tmp.jpg"
	c := exec.CommandContext(ctx, tool("ffmpeg"), "-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-ss", ts(at), "-i", "file:"+path,
		"-map", fmt.Sprintf("0:%d", stream), "-frames:v", "1", "-vf", "scale=480:-2,format=yuvj420p", "-q:v", "4", "-f", "image2", "-update", "1", tmp)
	quiet(c)
	b := &tailBuf{}
	c.Stderr = b
	if err := c.Run(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("%v %s", err, b.String())
	}
	return os.Rename(tmp, out)
}
