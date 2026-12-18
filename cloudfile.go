package main

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

// cloudFile читает файл с облачного диска наперёд и в несколько потоков: пока один кусок уходит
// в сеть, следующие уже загружаются. На коротких запросах (перемотка) лишнего не читает.
// При обрыве облака повторяет чтение.
type cloudFile struct {
	path      string
	size, pos int64
	seq       int64 // сколько подряд прочитано без перемотки
	cur       *piece
	queue     []*piece
	h         *handles
	start     time.Time
	wait      time.Duration // сколько ждали диск
	sent      int64
}

type piece struct {
	at   int64
	b    []byte
	err  error
	n    int // длина
	done chan struct{}
}

// handles — открытые копии файла: в Windows чтение через одну копию идёт по очереди
type handles struct {
	mu     sync.Mutex
	path   string
	free   []*os.File
	closed bool
}

func (h *handles) get() (*os.File, error) {
	h.mu.Lock()
	if n := len(h.free); n > 0 {
		f := h.free[n-1]
		h.free = h.free[:n-1]
		h.mu.Unlock()
		return f, nil
	}
	h.mu.Unlock()
	return os.Open(h.path)
}

func (h *handles) put(f *os.File) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		_ = f.Close()
		return
	}
	h.free = append(h.free, f)
}

func (h *handles) isClosed() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.closed }

func newCloudFile(path string, f *os.File, size int64) *cloudFile {
	return &cloudFile{path: path, size: size, start: time.Now(), h: &handles{path: path, free: []*os.File{f}}}
}

// report пишет в журнал скорость и что её ограничивало: диск с фильмами или сеть до зрителя
func (c *cloudFile) report(title string) {
	d := time.Since(c.start)
	if c.sent < 64<<20 || d < time.Second {
		return
	}
	why := "сеть до получателя"
	if c.wait*2 > d {
		why = "чтение диска с фильмами"
	}
	logf("Отдано %d МБ со скоростью %.1f МБ/с, медленнее всего: %s (%s)", c.sent>>20, float64(c.sent)/(1<<20)/d.Seconds(), why, title)
}

func (c *cloudFile) Close() {
	c.h.mu.Lock()
	c.h.closed = true
	for _, f := range c.h.free {
		_ = f.Close()
	}
	c.h.free = nil
	c.h.mu.Unlock()
}

func (c *cloudFile) Seek(o int64, wh int) (int64, error) {
	switch wh {
	case io.SeekCurrent:
		o += c.pos
	case io.SeekEnd:
		o += c.size
	}
	if o < 0 {
		return 0, os.ErrInvalid
	}
	if o != c.pos {
		c.seq = 0
	}
	c.pos = o
	return o, nil
}

const (
	pieceSmall = 256 << 10
	pieceBig   = 1 << 20
	aheadBig   = 6 // кусков наперёд
)

func (c *cloudFile) fetch(at int64, n int) *piece {
	if int64(n) > c.size-at {
		n = int(c.size - at)
	}
	p := &piece{at: at, n: n, done: make(chan struct{})}
	h := c.h
	go func() {
		defer close(p.done)
		buf := make([]byte, n)
		for try := 0; try < 4; try++ {
			if try > 0 {
				time.Sleep(time.Duration(try) * time.Second)
			}
			if h.isClosed() {
				p.err = os.ErrClosed
				return
			}
			f, err := h.get()
			if err != nil {
				p.err = err
				continue
			}
			k, err := f.ReadAt(buf, at)
			if k == n {
				h.put(f)
				p.b, p.err = buf, nil
				return
			}
			_ = f.Close()
			if p.err = err; err == nil || errors.Is(err, io.EOF) {
				p.err = io.ErrUnexpectedEOF
			}
		}
	}()
	return p
}

func (c *cloudFile) Read(b []byte) (int, error) {
	if c.pos >= c.size {
		return 0, io.EOF
	}
	if c.cur == nil || c.pos < c.cur.at || c.pos >= c.cur.at+int64(len(c.cur.b)) {
		c.cur = nil
		if len(c.queue) == 0 || c.queue[0].at != c.pos {
			c.queue = []*piece{c.fetch(c.pos, pieceSmall)}
		}
		p := c.queue[0]
		c.queue = c.queue[1:]
		c.fill(p) // следующие куски заказываем до ожидания этого
		t := time.Now()
		<-p.done
		c.wait += time.Since(t)
		if p.err != nil {
			c.queue = nil
			return 0, p.err
		}
		c.cur = p
	}
	n := copy(b, c.cur.b[c.pos-c.cur.at:])
	c.pos += int64(n)
	c.seq += int64(n)
	c.sent += int64(n)
	return n, nil
}

// fill: чем дольше читают подряд, тем больше запас
func (c *cloudFile) fill(p *piece) {
	want, size := 0, pieceSmall
	switch {
	case c.seq >= 4<<20:
		want, size = aheadBig, pieceBig
	case c.seq >= 1<<20:
		want, size = 2, pieceBig
	case c.seq > 0:
		want = 1
	}
	next := p.at + int64(p.n)
	if n := len(c.queue); n > 0 {
		l := c.queue[n-1]
		next = l.at + int64(l.n)
	}
	for len(c.queue) < want && next < c.size {
		q := c.fetch(next, size)
		c.queue = append(c.queue, q)
		next += int64(q.n)
	}
}

// fastListener: в Windows скорость одного соединения ограничена буфером отправки. С обычными 64 КБ
// и задержкой Москва — Казахстан в 60–80 мс это меньше 1 МБ/с при любом канале. 4 МБ снимают предел.
type fastListener struct{ net.Listener }

func (l fastListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if t, ok := c.(*net.TCPConn); ok && sendBuffer > 0 {
		_ = t.SetWriteBuffer(sendBuffer)
	}
	return c, err
}
