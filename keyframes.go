package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// keyframes — время ключевых кадров из оглавления файла (MKV Cues / MP4 stss).
// Читается только оглавление, а не весь фильм: для облака это несколько мегабайт вместо гигабайтов.
func (a *App) keyframes(id, path, sig string) []float64 {
	f := filepath.Join(a.st.dir, "index", id+".json")
	var c struct {
		Sig string
		T   []float64
	}
	if b, err := os.ReadFile(f); err == nil && json.Unmarshal(b, &c) == nil && c.Sig == sig {
		return c.T
	}
	var t []float64
	var err error
	if isURL(path) {
		ext := a.linkExt(id)
		if ext != ".mkv" && ext != ".webm" && ext != ".mp4" && ext != ".m4v" && ext != ".mov" {
			return nil
		}
		rf, e := openRange(path)
		if e != nil {
			return nil
		}
		t, err = readKeyframes(rf, ext)
	} else {
		fh, e := os.Open(path)
		if e != nil {
			return nil
		}
		defer fh.Close()
		t, err = readKeyframes(fh, strings.ToLower(filepath.Ext(path)))
	}
	if err != nil {
		logf("Оглавление не прочитано (%v): %s", err, path)
		var pe *os.PathError
		if errors.As(err, &pe) {
			return nil // ошибка чтения, а не формата: попробуем в другой раз
		}
	}
	sort.Float64s(t)
	c.Sig, c.T = sig, t
	if b, err := json.Marshal(c); err == nil {
		_ = os.WriteFile(f, b, 0o644)
	}
	return t
}

func readKeyframes(f io.ReadSeeker, ext string) (t []float64, err error) {
	defer func() {
		if r := recover(); r != nil {
			t, err = nil, fmt.Errorf("битое оглавление")
		}
	}()
	switch ext {
	case ".mkv", ".webm":
		return mkvCues(f)
	case ".mp4", ".m4v", ".mov":
		return mp4Sync(f)
	}
	return nil, nil
}

// ---------- MKV ----------

func ebmlNum(r io.Reader, keep bool) (uint64, int, error) {
	var b [8]byte
	if _, err := io.ReadFull(r, b[:1]); err != nil {
		return 0, 0, err
	}
	n := 1
	for m := byte(0x80); n <= 8 && b[0]&m == 0; m >>= 1 {
		n++
	}
	if n > 8 {
		return 0, 0, fmt.Errorf("не EBML")
	}
	if _, err := io.ReadFull(r, b[1:n]); err != nil {
		return 0, 0, err
	}
	v := uint64(b[0])
	if !keep {
		v &= 0xFF >> uint(n)
	}
	all := !keep && v == 0xFF>>uint(n)
	for _, c := range b[1:n] {
		v = v<<8 | uint64(c)
		all = all && c == 0xFF
	}
	if all {
		v = math.MaxUint64
	}
	return v, n, nil
}

type elem struct {
	id   uint64
	body []byte
}

func elems(b []byte) []elem {
	var out []elem
	r := strings.NewReader(string(b))
	for r.Len() > 0 {
		id, _, e1 := ebmlNum(r, true)
		sz, _, e2 := ebmlNum(r, false)
		if e1 != nil || e2 != nil || sz > uint64(r.Len()) {
			break
		}
		p := len(b) - r.Len()
		out = append(out, elem{id, b[p : p+int(sz)]})
		_, _ = r.Seek(int64(sz), io.SeekCurrent)
	}
	return out
}

func beUint(b []byte) (v uint64) {
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return
}

func mkvCues(f io.ReadSeeker) ([]float64, error) {
	const (
		idSegment, idSeekHead, idInfo, idTracks, idCues, idCluster = 0x18538067, 0x114D9B74, 0x1549A966, 0x1654AE6B, 0x1C53BB6B, 0x1F43B675
	)
	read := func() (id uint64, size uint64, err error) {
		if id, _, err = ebmlNum(f, true); err == nil {
			size, _, err = ebmlNum(f, false)
		}
		return
	}
	for {
		id, size, err := read()
		if err != nil {
			return nil, err
		}
		if id == idSegment {
			break
		}
		if size > 1<<20 {
			return nil, fmt.Errorf("не MKV")
		}
		if _, err := f.Seek(int64(size), io.SeekCurrent); err != nil {
			return nil, err
		}
	}
	base, _ := f.Seek(0, io.SeekCurrent)
	scale := uint64(1000000)
	video := uint64(0)
	var cues []byte
	pos := map[uint64]int64{}
	load := func(size uint64) ([]byte, error) {
		if size > 128<<20 {
			return nil, fmt.Errorf("слишком большой блок")
		}
		b := make([]byte, size)
		_, err := io.ReadFull(f, b)
		return b, err
	}
	handle := func(id uint64, b []byte) {
		switch id {
		case idSeekHead:
			for _, s := range elems(b) {
				var sid uint64
				sp := int64(-1)
				for _, e := range elems(s.body) {
					if e.id == 0x53AB {
						sid = beUint(e.body)
					} else if e.id == 0x53AC {
						sp = int64(beUint(e.body))
					}
				}
				if _, dup := pos[sid]; !dup && sp >= 0 {
					pos[sid] = base + sp
				}
			}
		case idInfo:
			for _, e := range elems(b) {
				if e.id == 0x2AD7B1 {
					scale = beUint(e.body)
				}
			}
		case idTracks:
			for _, t := range elems(b) {
				var num, typ uint64
				for _, e := range elems(t.body) {
					if e.id == 0xD7 {
						num = beUint(e.body)
					} else if e.id == 0x83 {
						typ = beUint(e.body)
					}
				}
				if typ == 1 && video == 0 {
					video = num
				}
			}
		case idCues:
			cues = b
		}
	}
	for i := 0; i < 200; i++ {
		id, size, err := read()
		if err != nil || id == idCluster || size == math.MaxUint64 {
			break
		}
		if id == idSeekHead || id == idInfo || id == idTracks || id == idCues {
			b, err := load(size)
			if err != nil {
				return nil, err
			}
			handle(id, b)
		} else if _, err := f.Seek(int64(size), io.SeekCurrent); err != nil {
			return nil, err
		}
	}
	for _, want := range []uint64{idSeekHead, idInfo, idTracks, idCues} {
		p, ok := pos[want]
		if !ok || want == idCues && cues != nil || want == idTracks && video != 0 {
			continue
		}
		if _, err := f.Seek(p, io.SeekStart); err != nil {
			return nil, err
		}
		id, size, err := read()
		if err != nil || id != want {
			continue
		}
		b, err := load(size)
		if err != nil {
			return nil, err
		}
		handle(id, b)
	}
	if cues == nil || video == 0 {
		return nil, fmt.Errorf("в MKV нет оглавления")
	}
	var out []float64
	for _, cp := range elems(cues) {
		var t uint64
		ok := false
		for _, e := range elems(cp.body) {
			if e.id == 0xB3 {
				t = beUint(e.body)
			} else if e.id == 0xB7 {
				for _, x := range elems(e.body) {
					if x.id == 0xF7 && beUint(x.body) == video {
						ok = true
					}
				}
			}
		}
		if ok {
			out = append(out, float64(t)*float64(scale)/1e9)
		}
	}
	return out, nil
}

// ---------- MP4 ----------

func boxes(b []byte, f func(typ string, body []byte)) {
	for len(b) >= 8 {
		n := uint64(binary.BigEndian.Uint32(b))
		h := uint64(8)
		if n == 1 && len(b) >= 16 {
			n, h = binary.BigEndian.Uint64(b[8:]), 16
		} else if n == 0 {
			n = uint64(len(b))
		}
		if n < h || n > uint64(len(b)) {
			return
		}
		f(string(b[4:8]), b[h:n])
		b = b[n:]
	}
}

func mp4Sync(f io.ReadSeeker) ([]float64, error) {
	var moov []byte
	for {
		var h [16]byte
		if _, err := io.ReadFull(f, h[:8]); err != nil {
			return nil, fmt.Errorf("в MP4 нет оглавления")
		}
		n, hs := uint64(binary.BigEndian.Uint32(h[:])), uint64(8)
		if n == 1 {
			if _, err := io.ReadFull(f, h[8:]); err != nil {
				return nil, err
			}
			n, hs = binary.BigEndian.Uint64(h[8:]), 16
		}
		if n < hs {
			return nil, fmt.Errorf("в MP4 нет оглавления")
		}
		if string(h[4:8]) == "moov" {
			if n > 256<<20 {
				return nil, fmt.Errorf("слишком большое оглавление")
			}
			moov = make([]byte, n-hs)
			if _, err := io.ReadFull(f, moov); err != nil {
				return nil, err
			}
			break
		}
		if _, err := f.Seek(int64(n-hs), io.SeekCurrent); err != nil {
			return nil, err
		}
	}
	u32 := binary.BigEndian.Uint32
	var out []float64
	mvScale := 0.0
	boxes(moov, func(t string, b []byte) {
		if t == "mvhd" {
			if b[0] == 1 {
				mvScale = float64(u32(b[20:]))
			} else {
				mvScale = float64(u32(b[12:]))
			}
		}
	})
	boxes(moov, func(t string, trak []byte) {
		if t != "trak" || out != nil {
			return
		}
		x := map[string][]byte{}
		var rec func(string, []byte)
		rec = func(t string, b []byte) {
			switch t {
			case "mdia", "minf", "stbl", "edts":
				boxes(b, rec)
			default:
				if _, dup := x[t]; !dup {
					x[t] = b
				}
			}
		}
		boxes(trak, rec)
		hd := x["hdlr"]
		if len(hd) < 12 || string(hd[8:12]) != "vide" || x["stts"] == nil {
			return
		}
		md := x["mdhd"]
		scale := float64(u32(md[12:]))
		if md[0] == 1 {
			scale = float64(u32(md[20:]))
		}
		shift := 0.0 // edit list: смещение начала
		if e := x["elst"]; len(e) >= 8 {
			o, sz := 8, 12
			if e[0] == 1 {
				sz = 20
			}
			for i := uint32(0); i < u32(e[4:]) && o+sz <= len(e); i++ {
				var dur float64
				var mt int64
				if e[0] == 1 {
					dur, mt = float64(binary.BigEndian.Uint64(e[o:])), int64(binary.BigEndian.Uint64(e[o+8:]))
				} else {
					dur, mt = float64(u32(e[o:])), int64(int32(u32(e[o+4:])))
				}
				if mt >= 0 {
					shift -= float64(mt) / scale
					break
				}
				if mvScale > 0 {
					shift += dur / mvScale
				}
				o += sz
			}
		}
		var sync map[uint32]bool
		if s := x["stss"]; s != nil {
			sync = map[uint32]bool{}
			for i := uint32(0); i < u32(s[4:]); i++ {
				sync[u32(s[8+4*i:])] = true
			}
		}
		ct := x["ctts"]
		ci, cleft, coff := uint32(0), uint32(0), int32(0)
		next := func() int32 {
			for ct != nil && cleft == 0 && ci < u32(ct[4:]) {
				cleft, coff = u32(ct[8+8*ci:]), int32(u32(ct[12+8*ci:]))
				ci++
			}
			if ct == nil || cleft == 0 {
				return 0
			}
			cleft--
			return coff
		}
		st := x["stts"]
		n, dts := uint32(1), uint64(0)
		out = []float64{}
		for i := uint32(0); i < u32(st[4:]); i++ {
			cnt, dl := u32(st[8+8*i:]), u32(st[12+8*i:])
			for j := uint32(0); j < cnt; j++ {
				c := next()
				if sync == nil || sync[n] {
					out = append(out, math.Max(0, (float64(dts)+float64(c))/scale+shift))
				}
				dts += uint64(dl)
				n++
			}
		}
	})
	if out == nil {
		return nil, fmt.Errorf("в MP4 нет видео")
	}
	return out, nil
}
