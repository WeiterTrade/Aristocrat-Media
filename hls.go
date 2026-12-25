package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Потоковая выдача кусками (HLS). Границы кусков известны заранее, поэтому перемотка точная.
// ffmpeg работает не быстрее, чем смотрят: запас около полутора минут, лишнее удаляется с диска.

const (
	ahead   = 90.0 // запас готового видео, секунд
	tsShift = 10.0 // общий сдвиг времени: у первых кадров оно бывает отрицательным
)

var errStopped = errors.New("остановлено")
var errBusy = errors.New("сервер уже перекодирует видео для другого зрителя")

type hlsOpt struct {
	trans      bool
	maxW, maxH int
	vbr, abr   int
	channels   int
	segLen     float64
	aidx       int  // выбранная звуковая дорожка (абсолютный индекс потока); -1 — по умолчанию
	noaudio    bool // video-only вариант (звук идёт отдельными HLS-дорожками)
}

type hlsSession struct {
	key, device, title string
	path               string
	opt                hlsOpt
	probe              *Probe
	seg                []float64 // начало каждого куска; последний элемент — конец фильма
	dir                string
	h                  *HLS

	mu         sync.Mutex
	done       map[int]string
	cur        *hlsRun // работающий ffmpeg
	runs       int
	want       int
	fails      int
	last       time.Time
	closed     bool
	audStarted map[int]bool // дорожки, для которых запущен последовательный проход
	audCmds    []*exec.Cmd  // процессы этих проходов (чтобы убить при закрытии)
}

// hlsRun — один запуск ffmpeg: поток читается из трубы и режется на куски
type hlsRun struct {
	cmd    *exec.Cmd
	dir    string
	prod   int // какой кусок делается сейчас
	killed bool
	exited chan struct{}
}

type HLS struct {
	a   *App
	mu  sync.Mutex
	s   map[string]*hlsSession
	dir string
}

func newHLS(a *App) *HLS {
	h := &HLS{a: a, s: map[string]*hlsSession{}, dir: filepath.Join(a.st.dir, "temp")}
	_ = os.RemoveAll(h.dir)
	_ = os.MkdirAll(h.dir, 0o755)
	go h.janitor()
	return h
}

func (h *HLS) list() []*hlsSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	var l []*hlsSession
	for _, s := range h.s {
		l = append(l, s)
	}
	return l
}

func (h *HLS) janitor() {
	h.a.every(time.Second, func() {
		for _, s := range h.list() {
			s.mu.Lock()
			idle := time.Since(s.last)
			if idle > 3*time.Minute {
				s.kill()
			}
			for n, f := range s.done {
				if s.seg[n] < s.seg[s.want]-120 || s.seg[n] > s.seg[s.want]+400 {
					_ = os.Remove(f)
					delete(s.done, n)
				}
			}
			s.mu.Unlock()
			if idle > 30*time.Minute {
				h.close(s)
			}
		}
	})
}

func (h *HLS) close(s *hlsSession) {
	h.mu.Lock()
	if h.s[s.key] == s {
		delete(h.s, s.key)
	}
	h.mu.Unlock()
	s.mu.Lock()
	s.closed = true
	r := s.cur
	s.kill()
	for _, c := range s.audCmds { // остановить проходы звуковых дорожек
		if c != nil && c.Process != nil {
			_ = c.Process.Kill()
		}
	}
	s.audCmds = nil
	s.mu.Unlock()
	if r != nil { // Windows не даст удалить папку, пока ffmpeg и запись не закончились
		select {
		case <-r.exited:
		case <-time.After(5 * time.Second):
		}
	}
	_ = os.RemoveAll(s.dir)
}

// closeBy — программа сообщила, что просмотр закончен
func (h *HLS) closeBy(play, device string) {
	if play == "" {
		return
	}
	for _, s := range h.list() {
		if strings.HasPrefix(s.key, play+"|") && (device == "" || s.device == device) {
			h.close(s)
		}
	}
}

func (h *HLS) closeAll() {
	for _, s := range h.list() {
		h.close(s)
	}
}

func segments(kf []float64, dur, l float64, trans bool) []float64 {
	if dur < 0.5 {
		dur = 0.5
	}
	out := []float64{0}
	if trans || len(kf) < 2 {
		if !trans && l < 10 {
			l = 10 // оглавления нет: границы приблизительные
		}
		for t := l; t < dur-l/3; t += l {
			out = append(out, t)
		}
	} else {
		for _, t := range kf {
			if t >= out[len(out)-1]+l-0.05 && t < dur-0.5 {
				out = append(out, t)
			}
		}
	}
	return append(out, dur)
}

func (h *HLS) session(id string, m *Movie, play, device string, o hlsOpt) (*hlsSession, error) {
	key := fmt.Sprintf("%s|%s|%s|%+v", play, device, id, o)
	h.mu.Lock()
	if s := h.s[key]; s != nil {
		h.mu.Unlock()
		return s, nil
	}
	h.mu.Unlock()
	p := m.Probe
	if p == nil || p.Duration <= 0 {
		return nil, fmt.Errorf("файл ещё не прочитан")
	}
	var kf []float64
	if !o.trans {
		kf = h.a.keyframes(id, m.Path, m.sig())
	}
	s := &hlsSession{key: key, device: device, title: m.meta().Title, path: m.Path, opt: o, probe: p, h: h, done: map[int]string{}, last: time.Now(),
		seg: segments(kf, p.Duration, o.segLen, o.trans), dir: filepath.Join(h.dir, newID())}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, err
	}
	h.mu.Lock()
	if x := h.s[key]; x != nil {
		h.mu.Unlock()
		_ = os.RemoveAll(s.dir)
		return x, nil
	}
	h.s[key] = s
	h.mu.Unlock()
	// Прежний просмотр этого же устройства больше не нужен (сменили фильм или качество)
	if play != "" && !strings.HasPrefix(play, "aadl") {
		for _, x := range h.list() {
			if x != s && x.device == device && device != "" && !strings.HasPrefix(x.key, "aadl") {
				h.close(x)
			}
		}
	}
	return s, nil
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// kill останавливает ffmpeg (под замком s.mu)
func (s *hlsSession) kill() {
	if r := s.cur; r != nil {
		r.killed = true
		_ = r.cmd.Process.Kill()
		s.cur = nil
	}
}

func ts(v float64) string { return strconv.FormatFloat(v, 'f', 3, 64) }

// run запускает ffmpeg с куска n (под замком s.mu)
func (s *hlsSession) run(n int) error {
	s.kill()
	bin := tool("ffmpeg")
	if bin == "" {
		return fmt.Errorf("не найден ffmpeg")
	}
	if s.opt.trans {
		if err := s.h.slot(s); err != nil {
			return err
		}
	}
	s.runs++
	r := &hlsRun{dir: filepath.Join(s.dir, strconv.Itoa(s.runs)), prod: n, exited: make(chan struct{})}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		return err
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	if at := s.seg[n]; at > 0 {
		if !s.opt.trans {
			// Без этой добавки ffmpeg начинает с предыдущего ключевого кадра и зря читает облако
			if e := strings.ToLower(filepath.Ext(s.path)); e == ".mkv" || e == ".webm" {
				at += 0.15
			} else {
				at += 0.02
			}
		}
		args = append(args, "-ss", ts(at))
	}
	args = append(args, "-copyts", "-i", "file:"+s.path)
	v := s.probe.video()
	var au []*Stream
	if !s.opt.noaudio { // video-only вариант отдаёт звук отдельными HLS-дорожками
		au = s.probe.audios(s.opt.aidx) // выбранная дорожка или ВСЕ (чтобы плеер показывал список)
	}
	args = append(args, "-map", fmt.Sprintf("0:%d", v.Index))
	for _, a := range au {
		args = append(args, "-map", fmt.Sprintf("0:%d", a.Index))
	}
	args = append(args, "-sn", "-dn", "-map_metadata", "-1", "-map_chapters", "-1")
	if s.opt.trans {
		w, ht := s.opt.maxW, s.opt.maxH
		if ht <= 0 {
			w, ht = 1920, 1080
		}
		if w <= 0 {
			w = ht*16/9 + 1
		}
		br := s.opt.vbr
		if br < 100000 || br > 20000000 {
			br = 8000000
		}
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "23", "-maxrate", strconv.Itoa(br), "-bufsize", strconv.Itoa(br*2),
			"-vf", fmt.Sprintf("scale=w='min(iw,%d)':h='min(ih,%d)':force_original_aspect_ratio=decrease:force_divisible_by=2,format=yuv420p", w, ht),
			"-force_key_frames", fmt.Sprintf("expr:if(eq(n_forced,0),st(1,t)+1,gte(t,ld(1)+n_forced*%g-0.001))", s.opt.segLen), "-sc_threshold", "0")
	} else {
		args = append(args, "-c:v", "copy")
	}
	if len(au) > 0 {
		copyOK := !s.opt.trans
		for _, a := range au {
			if a.Codec != "aac" && a.Codec != "mp3" {
				copyOK = false
			}
		}
		if copyOK {
			args = append(args, "-c:a", "copy")
		} else {
			ch := s.opt.channels
			if ch < 1 || ch > 8 {
				ch = 2
			}
			br := s.opt.abr
			if br < 32000 {
				br = 96000 * ch
				if br > 384000 {
					br = 384000
				}
			}
			args = append(args, "-c:a", "aac", "-ac", strconv.Itoa(ch), "-b:a", strconv.Itoa(br), "-ar", "48000")
		}
		// Подписи дорожек (язык/название), чтобы плеер показывал их различимо —
		// добавляем после -map_metadata -1, который снял общие метаданные.
		for i, a := range au {
			if a.Lang != "" && a.Lang != "und" {
				args = append(args, fmt.Sprintf("-metadata:s:a:%d", i), "language="+a.Lang)
			}
			if a.Title != "" {
				args = append(args, fmt.Sprintf("-metadata:s:a:%d", i), "title="+a.Title)
			}
		}
	}
	args = append(args, "-max_muxing_queue_size", "4096", "-avoid_negative_ts", "disabled", "-output_ts_offset", ts(tsShift), "-muxdelay", "0", "-muxpreload", "0",
		"-mpegts_copyts", "1", "-f", "mpegts", "pipe:1")
	c := exec.Command(bin, args...)
	quiet(c)
	errb := &tailBuf{}
	c.Stderr = errb
	out, err := c.StdoutPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return err
	}
	r.cmd = c
	s.cur = r
	go func() {
		defer close(r.exited)
		waited := false
		wait := func() error { waited = true; return c.Wait() }
		err := s.split(r, bufio.NewReaderSize(out, 188*1024), wait)
		if !waited {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.killed {
			return
		}
		s.cur = nil
		if err != nil {
			s.fails++
			logf("ffmpeg: %v %s (%s)", err, errb.String(), s.path)
		}
	}()
	return nil
}

// split режет поток MPEG-TS по ключевым кадрам в заранее известных местах.
// Когда запас достаточный, перестаёт читать трубу — ffmpeg сам ждёт.
func (s *hlsSession) split(r *hlsRun, in io.Reader, wait func() error) (err error) {
	var pat, pmt, p [188]byte
	pmtPID, vPID := -1, -1
	var f *os.File
	var w *bufio.Writer
	name := func(n int) string { return filepath.Join(r.dir, strconv.Itoa(n)+".ts") }
	finish := func(ok bool) error {
		if f == nil {
			return nil
		}
		e := w.Flush()
		if e2 := f.Close(); e == nil {
			e = e2
		}
		f = nil
		s.mu.Lock()
		defer s.mu.Unlock()
		if !ok || e != nil || s.closed || r.killed {
			_ = os.Remove(name(r.prod))
			if e == nil && ok {
				e = errStopped
			}
			return e
		}
		s.done[r.prod] = name(r.prod)
		s.fails = 0
		r.prod++
		return nil
	}
	open := func() error {
		var e error
		if f, e = os.Create(name(r.prod)); e != nil {
			return e
		}
		w = bufio.NewWriterSize(f, 256<<10)
		_, _ = w.Write(pat[:])
		_, e = w.Write(pmt[:])
		return e
	}
	defer func() {
		if f != nil {
			_ = finish(false)
		}
	}()
	end := len(s.seg) - 1
	for {
		if _, e := io.ReadFull(in, p[:]); e == io.EOF {
			break
		} else if e != nil {
			return e
		}
		if p[0] != 0x47 {
			return fmt.Errorf("сбой потока")
		}
		pid := int(p[1]&0x1F)<<8 | int(p[2])
		start := p[1]&0x40 != 0
		off := 4
		key := false
		if p[3]&0x20 != 0 {
			if p[4] > 0 {
				key = p[5]&0x40 != 0
			}
			off = 5 + int(p[4])
		}
		if pid == 0 {
			pat = p
			if start && off+13 <= 188 {
				pmtPID = int(p[off+11]&0x1F)<<8 | int(p[off+12])
			}
			continue // таблицы пишем сами в начало каждого куска
		}
		if pid == pmtPID {
			pmt = p
			continue
		}
		if start && off+14 <= 188 && p[off] == 0 && p[off+1] == 0 && p[off+2] == 1 {
			if vPID < 0 && p[off+3]&0xF0 == 0xE0 {
				vPID = pid
			}
			if pid == vPID && key && p[off+7]&0x80 != 0 {
				b := p[off+9:]
				pts := float64(int64(b[0]>>1&7)<<30|int64(b[1])<<22|int64(b[2]>>1)<<15|int64(b[3])<<7|int64(b[4]>>1))/90000 - tsShift
				switch {
				case f == nil && pts >= s.seg[r.prod]-0.06:
					if e := open(); e != nil {
						return e
					}
				case f != nil && r.prod+1 < end && pts >= s.seg[r.prod+1]-0.06:
					if e := finish(true); e != nil {
						return e
					}
					if !s.room(r) {
						return errStopped
					}
					if e := open(); e != nil {
						return e
					}
				}
			}
		}
		if f != nil {
			if _, e := w.Write(p[:]); e != nil {
				return e
			}
		}
	}
	// Труба закрылась: это конец фильма или ffmpeg прервался?
	if e := wait(); e != nil {
		return e
	}
	// Конец файла. Если видео короче, чем обещано, остаток — пустые куски
	if f == nil {
		return fmt.Errorf("видео не прочитано")
	}
	if e := finish(true); e != nil {
		return e
	}
	for r.prod < end {
		if e := open(); e != nil {
			return e
		}
		if e := finish(true); e != nil {
			return e
		}
	}
	return nil
}

// room ждёт, пока зритель не приблизится к готовому запасу
func (s *hlsSession) room(r *hlsRun) bool {
	for {
		s.mu.Lock()
		ok := s.seg[r.prod]-s.seg[s.want] < ahead
		dead := r.killed || s.closed
		s.mu.Unlock()
		if dead {
			return false
		}
		if ok {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
}

type tailBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (t *tailBuf) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.b.Len() < 2000 {
		t.b.Write(p)
	}
	return len(p), nil
}
func (t *tailBuf) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(t.b.String())
}

// slot — не больше MaxTranscodes полных перекодирований сразу: на слабом сервере иначе тормозит у всех
func (h *HLS) slot(me *hlsSession) error {
	h.a.st.mu.RLock()
	max := h.a.st.d.Config.MaxTranscodes
	h.a.st.mu.RUnlock()
	if max <= 0 {
		return fmt.Errorf("перекодирование выключено в настройках сервера")
	}
	busy := 0
	all := h.list()
	if h.a.mgr != nil {
		all = h.a.mgr.sessions(h.a, all) // процессор один на все серверы
	}
	for _, s := range all {
		if s == me || !s.opt.trans {
			continue
		}
		if !s.mu.TryLock() {
			busy++
			continue
		}
		if s.cur != nil && time.Since(s.last) < time.Minute {
			busy++
		} else if s.cur != nil {
			s.kill()
		}
		s.mu.Unlock()
	}
	if busy >= max {
		return errBusy
	}
	return nil
}

// get ждёт готовности куска n
func (s *hlsSession) get(ctx context.Context, n int) (string, error) {
	if n < 0 || n >= len(s.seg)-1 {
		return "", os.ErrNotExist
	}
	dl := time.Now().Add(3 * time.Minute)
	s.mu.Lock()
	s.want, s.last, s.fails = n, time.Now(), 0
	for {
		if s.closed {
			s.mu.Unlock()
			return "", os.ErrNotExist
		}
		if f := s.done[n]; f != "" {
			s.mu.Unlock()
			return f, nil
		}
		if s.fails >= 3 {
			s.mu.Unlock()
			return "", fmt.Errorf("не удалось прочитать видео")
		}
		if s.want == n { // решает последний запрос: старые, прерванные перемоткой, не мешают
			far := 4
			if s.opt.trans {
				far = 2
			}
			if s.cur == nil || n < s.cur.prod || n > s.cur.prod+far {
				if err := s.run(n); err != nil {
					s.mu.Unlock()
					return "", err
				}
			}
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(60 * time.Millisecond):
		}
		if time.Now().After(dl) {
			return "", fmt.Errorf("видео читается слишком долго")
		}
		s.mu.Lock()
		s.last = time.Now()
	}
}

func (s *hlsSession) playlist(query string) string {
	var b strings.Builder
	max := 0.0
	for i := 1; i < len(s.seg); i++ {
		max = math.Max(max, s.seg[i]-s.seg[i-1])
	}
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-INDEPENDENT-SEGMENTS\n", int(math.Ceil(max)))
	for i := 0; i+1 < len(s.seg); i++ {
		fmt.Fprintf(&b, "#EXTINF:%.4f,\nhls1/main/%d.ts?%s\n", s.seg[i+1]-s.seg[i], i, query)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// audioPlaylistText — плейлист отдельной звуковой дорожки k с теми же границами
// кусков, что и видео (для синхронности).
func (s *hlsSession) audioPlaylistText(k int, query string) string {
	var b strings.Builder
	max := 0.0
	for i := 1; i < len(s.seg); i++ {
		max = math.Max(max, s.seg[i]-s.seg[i-1])
	}
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-INDEPENDENT-SEGMENTS\n", int(math.Ceil(max)))
	for i := 0; i+1 < len(s.seg); i++ {
		fmt.Fprintf(&b, "#EXTINF:%.4f,\nhls1/audio_%d/%d.ts?%s\n", s.seg[i+1]-s.seg[i], k, i, query)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// startAudioPass запускает ОДИН ffmpeg, который читает файл ПОДРЯД (без перемоток) и
// режет звуковую дорожку k на сегменты aud_k_%d.ts, выровненные по границам видео.
// Запускается один раз на дорожку. Последовательное чтение дружелюбно к облачному
// хранилищу на Telegram — в отличие от прежней нарезки по кусочкам с перемоткой,
// из-за которой и были зависания.
func (s *hlsSession) startAudioPass(k int, au *Stream) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.audStarted == nil {
		s.audStarted = map[int]bool{}
	}
	if s.audStarted[k] {
		s.mu.Unlock()
		return
	}
	s.audStarted[k] = true
	s.mu.Unlock()

	bin := tool("ffmpeg")
	if bin == "" {
		return
	}
	var tb []string // внутренние границы сегментов (в исходной шкале времени)
	for i := 1; i+1 < len(s.seg); i++ {
		tb = append(tb, ts(s.seg[i]))
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin",
		"-copyts", "-i", "file:" + s.path,
		"-map", fmt.Sprintf("0:%d", au.Index), "-vn",
		"-c:a", "aac", "-ac", "2", "-b:a", "160000", "-ar", "48000",
		"-max_muxing_queue_size", "4096", "-avoid_negative_ts", "disabled",
		"-output_ts_offset", ts(tsShift), "-muxdelay", "0", "-muxpreload", "0", "-mpegts_copyts", "1",
		"-f", "segment", "-segment_format", "mpegts", "-segment_time_delta", "0.1",
		"-reset_timestamps", "0", "-segment_start_number", "0"}
	if len(tb) > 0 {
		args = append(args, "-segment_times", strings.Join(tb, ","))
	}
	args = append(args, filepath.Join(s.dir, fmt.Sprintf("aud_%d_%%d.ts", k)))
	c := exec.Command(bin, args...)
	quiet(c)
	if err := c.Start(); err != nil {
		s.mu.Lock()
		s.audStarted[k] = false
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	s.audCmds = append(s.audCmds, c)
	s.mu.Unlock()
	go func() { _ = c.Wait() }()
}

func audioLabel(s *Stream, k int) string {
	var parts []string
	if s.Title != "" {
		parts = append(parts, strings.ReplaceAll(s.Title, "\"", "'"))
	}
	if s.Lang != "" && s.Lang != "und" {
		parts = append(parts, strings.ToUpper(s.Lang[:1])+s.Lang[1:])
	}
	switch s.Chs {
	case 1:
		parts = append(parts, "моно")
	case 2:
		parts = append(parts, "стерео")
	case 6:
		parts = append(parts, "5.1")
	case 8:
		parts = append(parts, "7.1")
	}
	if len(parts) == 0 {
		return fmt.Sprintf("Дорожка %d", k+1)
	}
	return strings.Join(parts, " · ")
}
