package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"aristocratmedia/internal/ximg/draw"
	_ "aristocratmedia/internal/ximg/webp"
)

var imgSlots = make(chan struct{}, 2) // картинки большие, памяти мало

// serveImage отдаёт картинку нужного размера. Готовое хранится на диске, поэтому постер
// виден, даже если облако сейчас отключено.
func (a *App) serveImage(w http.ResponseWriter, r *http.Request, im Img, maxW, maxH int) {
	h := sha1.Sum([]byte(fmt.Sprintf("%s|%s|%d|%d", im.Path, im.Sig, maxW, maxH)))
	name := hex.EncodeToString(h[:])
	dir := filepath.Join(a.st.dir, "cache", name[:2])
	f := filepath.Join(dir, name)
	w.Header().Set("Cache-Control", "public, max-age=604800")
	w.Header().Set("ETag", `"`+name+`"`)
	if !exists(f) {
		imgSlots <- struct{}{}
		err := func() error {
			defer func() { <-imgSlots }()
			if exists(f) {
				return nil
			}
			b, err := readSmall(im.Path, 64<<20)
			if err != nil {
				return err
			}
			b = resize(b, maxW, maxH)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			tmp := f + "." + newID()[:6]
			if err := os.WriteFile(tmp, b, 0o644); err != nil {
				return err
			}
			return os.Rename(tmp, f)
		}()
		if err != nil && !exists(f) {
			w.Header().Del("Cache-Control")
			w.Header().Del("ETag")
			http.Error(w, "картинка недоступна", http.StatusNotFound)
			return
		}
	}
	fh, err := os.Open(f)
	if err != nil {
		http.Error(w, "картинка недоступна", http.StatusNotFound)
		return
	}
	defer fh.Close()
	var head [512]byte
	n, _ := io.ReadFull(fh, head[:])
	w.Header().Set("Content-Type", http.DetectContentType(head[:n]))
	_, _ = fh.Seek(0, io.SeekStart)
	http.ServeContent(w, r, "", time.Time{}, fh)
}

func resize(b []byte, maxW, maxH int) []byte {
	c, kind, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || c.Width*c.Height > 80e6 || c.Width == 0 || c.Height == 0 {
		return b
	}
	k := 1.0
	if maxW > 0 && float64(maxW)/float64(c.Width) < k {
		k = float64(maxW) / float64(c.Width)
	}
	if maxH > 0 && float64(maxH)/float64(c.Height) < k {
		k = float64(maxH) / float64(c.Height)
	}
	if k > 0.98 {
		return b
	}
	src, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return b
	}
	dst := image.NewRGBA(image.Rect(0, 0, int(float64(c.Width)*k+.5), int(float64(c.Height)*k+.5)))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	var out bytes.Buffer
	if kind == "png" && !dst.Opaque() {
		err = png.Encode(&out, dst) // диски с прозрачным фоном
	} else {
		err = jpeg.Encode(&out, dst, &jpeg.Options{Quality: 88})
	}
	if err != nil {
		return b
	}
	return out.Bytes()
}

// trimCache держит кэш картинок в пределах 1 ГБ
func (a *App) trimCache() {
	type fi struct {
		p string
		s int64
		t time.Time
	}
	work := func() {
		var l []fi
		total := int64(0)
		_ = filepath.Walk(filepath.Join(a.st.dir, "cache"), func(p string, i os.FileInfo, err error) error {
			if err == nil && !i.IsDir() {
				l = append(l, fi{p, i.Size(), i.ModTime()})
				total += i.Size()
			}
			return nil
		})
		sort.Slice(l, func(i, j int) bool { return l[i].t.Before(l[j].t) })
		for _, f := range l {
			if total <= 1<<30 {
				break
			}
			if os.Remove(f.p) == nil {
				total -= f.s
			}
		}
	}
	work()
	a.every(12*time.Hour, work)
}

// readUpload принимает картинку как Jellyfin (base64) или обычными байтами
func readUpload(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, 64<<20))
	if err != nil {
		return nil, err
	}
	if d, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(b))); err == nil && len(d) > 0 {
		b = d
	}
	if _, _, err := image.DecodeConfig(bytes.NewReader(b)); err != nil {
		return nil, fmt.Errorf("это не картинка")
	}
	return b, nil
}

func (a *App) saveImage(sub, name string, b []byte) (Img, error) {
	p := filepath.Join(a.st.dir, sub, name)
	if err := os.WriteFile(p+".tmp", b, 0o644); err != nil {
		return Img{}, err
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		return Img{}, err
	}
	h := sha1.Sum(b)
	return Img{p, hex.EncodeToString(h[:8])}, nil
}
