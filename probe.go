package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

func tool(name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if exe, err := os.Executable(); err == nil {
		for _, p := range []string{filepath.Join(filepath.Dir(exe), name), filepath.Join(filepath.Dir(exe), "ffmpeg", name)} {
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	if p := "/usr/lib/aristocrat-media/" + name; runtime.GOOS == "linux" && exists(p) {
		return p // из нашего пакета
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

var probeLocks sync.Map

// probeMovie читает длительность и дорожки. Медленное облако — не ошибка: ждём до 20 минут,
// при неудаче фильм остаётся в списке, а попытка повторится.
func (a *App) probeMovie(id string) {
	l, _ := probeLocks.LoadOrStore(id, &sync.Mutex{})
	mu := l.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	a.st.mu.RLock()
	m := a.st.d.Movies[id]
	var path, sig string
	done := true
	if m != nil {
		path, sig = a.st.d.input(m), m.sig()
		done = m.ProbeSig == sig
	}
	a.st.mu.RUnlock()
	if done {
		return
	}
	p, err := runProbe(path)
	a.st.change(false, func(d *Data) {
		m := d.Movies[id]
		if m == nil || m.sig() != sig {
			return
		}
		if err != nil {
			m.ProbeErr = hideKeys(err.Error())
			m.ProbeTries++
			return
		}
		m.Probe, m.ProbeSig, m.ProbeErr, m.ProbeTries = p, sig, "", 0
	})
	if err != nil {
		logf("Не удалось прочитать %s: %v (попробую позже)", path, err)
		return
	}
	a.keyframes(id, path, sig) // заранее, чтобы просмотр начинался быстро
}

func runProbe(path string) (*Probe, error) {
	bin := tool("ffprobe")
	if bin == "" {
		return nil, fmt.Errorf("не найден ffprobe")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, bin, append([]string{"-v", "error", "-print_format", "json", "-show_format", "-show_streams", "-show_chapters"}, ffIn(path)...)...)
	quiet(c)
	var errb bytes.Buffer
	c.Stderr = &errb
	out, err := c.Output()
	if err != nil {
		t := strings.TrimSpace(errb.String())
		if len(t) > 300 {
			t = t[:300]
		}
		return nil, fmt.Errorf("%v %s", err, t)
	}
	var r struct {
		Streams []struct {
			Index       int    `json:"index"`
			Type        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			Profile     string `json:"profile"`
			Width       int    `json:"width"`
			Height      int    `json:"height"`
			Channels    int    `json:"channels"`
			BitRate     string `json:"bit_rate"`
			Tags        map[string]string
			Disposition map[string]int
		}
		Format struct {
			Duration string `json:"duration"`
			BitRate  string `json:"bit_rate"`
		}
		Chapters []struct {
			Start string `json:"start_time"`
			Tags  map[string]string
		}
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, err
	}
	p := &Probe{}
	p.Duration, _ = strconv.ParseFloat(r.Format.Duration, 64)
	p.BitRate, _ = strconv.Atoi(r.Format.BitRate)
	tag := func(t map[string]string, k string) string {
		for a, v := range t {
			if strings.EqualFold(a, k) {
				return v
			}
		}
		return ""
	}
	for _, s := range r.Streams {
		if s.Disposition["attached_pic"] == 1 || s.Type != "video" && s.Type != "audio" && s.Type != "subtitle" {
			continue
		}
		br, _ := strconv.Atoi(s.BitRate)
		p.Streams = append(p.Streams, Stream{Index: s.Index, Type: s.Type, Codec: s.Codec, Lang: tag(s.Tags, "language"), Title: tag(s.Tags, "title"),
			Profile: s.Profile, Width: s.Width, Height: s.Height, Chs: s.Channels, Default: s.Disposition["default"] == 1, BitRate: br})
	}
	if isURL(path) && p.Duration <= 0 {
		return nil, fmt.Errorf("у видео нет длительности: прямой эфир не поддерживается")
	}
	if p.video() == nil {
		return nil, fmt.Errorf("в файле нет видео (возможно, он ещё не докачан)")
	}
	for _, c := range r.Chapters {
		t, _ := strconv.ParseFloat(c.Start, 64)
		p.Chapters = append(p.Chapters, Chapter{t, tag(c.Tags, "title")})
	}
	return p, nil
}

func (p *Probe) video() *Stream {
	for i := range p.Streams {
		if p.Streams[i].Type == "video" {
			return &p.Streams[i]
		}
	}
	return nil
}

func (p *Probe) audio() *Stream {
	var first *Stream
	for i := range p.Streams {
		if s := &p.Streams[i]; s.Type == "audio" {
			if s.Default {
				return s
			}
			if first == nil {
				first = s
			}
		}
	}
	return first
}

// audioAt возвращает звуковую дорожку с заданным абсолютным индексом потока
// (как в MediaStreams/AudioStreamIndex); при idx < 0 или отсутствии такой
// дорожки — дорожку по умолчанию.
func (p *Probe) audioAt(idx int) *Stream {
	if idx >= 0 {
		for i := range p.Streams {
			if s := &p.Streams[i]; s.Type == "audio" && s.Index == idx {
				return s
			}
		}
	}
	return p.audio()
}

// audios возвращает дорожки для вывода в поток: при idx >= 0 — только выбранную,
// иначе ВСЕ звуковые дорожки, чтобы плеер показывал их список для выбора.
func (p *Probe) audios(idx int) []*Stream {
	if idx >= 0 {
		if s := p.audioAt(idx); s != nil {
			return []*Stream{s}
		}
		return nil
	}
	var out []*Stream
	for i := range p.Streams {
		if p.Streams[i].Type == "audio" {
			out = append(out, &p.Streams[i])
		}
	}
	return out
}
