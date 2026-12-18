package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBackupDue(t *testing.T) {
	d := func(day, h int) time.Time { return time.Date(2026, 12, day, h, 30, 0, 0, time.Local) }
	for i, c := range []struct {
		now, last time.Time
		want      bool
	}{{d(18, 5), d(17, 4), true}, {d(18, 5), d(18, 4), false}, {d(18, 3), d(17, 4), false}, {d(18, 3), d(16, 4), true}, {d(18, 3), time.Time{}, true}} {
		if backupDue(c.now, c.last, 4) != c.want {
			t.Error(i)
		}
	}
}

func TestPrune(t *testing.T) {
	var l []backPack
	for i := 0; i < 40; i++ {
		p := backPack{Name: fmt.Sprint(i)}
		if i > 0 {
			p.Needs = []string{"0"}
		}
		if i >= 5 {
			p.Needs = append(p.Needs, "5")
		}
		l = append(l, p)
	}
	n := 0
	l = prune(l, func(string) bool { n++; return true })
	if len(l) != 32 || n != 8 || l[0].Name != "0" || l[1].Name != "5" || l[2].Name != "10" {
		t.Fatal(len(l), n, l)
	}
}

func TestRebase(t *testing.T) {
	d := Data{People: map[string]*Person{"a": {Image: &Img{Path: `C:\Users\Олег\AppData\Roaming\AristocratMedia\people\x`}}},
		Movies: map[string]*Movie{"m": {Uploaded: map[string]Img{"Primary": {Path: `c:\users\Олег\AppData\Roaming\aristocratmedia\images\y`}, "Disc": {Path: `M:\z.jpg`}}}}}
	d.rebase(`C:\Users\Олег\AppData\Roaming\AristocratMedia`, "/new")
	if p := d.People["a"].Image.Path; p != filepath.Join("/new", "people", "x") {
		t.Error(p)
	}
	if u := d.Movies["m"].Uploaded; u["Primary"].Path != filepath.Join("/new", "images", "y") || u["Disc"].Path != `M:\z.jpg` {
		t.Error(u)
	}
}

// Прерванное восстановление продолжается с того же места
func TestFinishRestoreResume(t *testing.T) {
	d := t.TempDir()
	w := func(p, s string) {
		p = filepath.Join(d, p)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(s), 0o644)
	}
	w("images/a", "new")
	w("restore/db.json", "new")
	w("restore.ready", "moved")
	if err := finishRestore(d); err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(filepath.Join(d, "images/a"))
	b, _ := os.ReadFile(filepath.Join(d, "db.json"))
	if string(a) != "new" || string(b) != "new" || exists(filepath.Join(d, "restore.ready")) {
		t.Fatal(string(a), string(b))
	}
}
