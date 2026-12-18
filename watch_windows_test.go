package main

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestWatchDir(t *testing.T) {
	if os.Getenv("AM_WATCH_TEST") == "" {
		t.Skip("только отдельным шагом сборки")
	}
	d := t.TempDir()
	_ = os.MkdirAll(filepath.Join(d, "a", "b"), 0o755)
	var n atomic.Int32
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- watchDir(d, stop, func() { n.Add(1) }) }()
	time.Sleep(time.Second)
	for _, p := range []string{"x.mkv", "a/y.nfo", "a/b/Фильм.mkv"} {
		n.Store(0)
		if err := os.WriteFile(filepath.Join(d, p), []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(1500 * time.Millisecond)
		if n.Load() == 0 {
			t.Errorf("нет сообщения: %s", p)
		}
	}
	n.Store(0)
	_ = os.WriteFile(filepath.Join(d, "z.txt"), []byte("1"), 0o644)
	time.Sleep(1500 * time.Millisecond)
	if n.Load() != 0 {
		t.Error("лишнее сообщение")
	}
	f, _ := os.Create(filepath.Join(d, "w.mkv"))
	if !writing(f.Name()) {
		t.Error("не видно, что файл пишут")
	}
	f.Close()
	if writing(f.Name()) {
		t.Error("файл уже закрыт")
	}
	close(stop)
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(8 * time.Second):
		t.Error("не остановилось")
	}
}
