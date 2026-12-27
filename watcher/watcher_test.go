package watcher

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
)

func waitForChange(t *testing.T, w *Watcher) {
	t.Helper()
	select {
	case <-w.ChangedFilesCn:
	case err := <-w.ErrorsCn:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for change, watching %v", w.fsnWatcher.WatchList())
	}
}

func TestRenameSubdirectory(t *testing.T) {
	root := t.TempDir()
	before, after := filepath.Join(root, "before"), filepath.Join(root, "after")
	if err := os.Mkdir(before, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(before, "main.go"), []byte("package main"), 0644); err != nil {
		t.Fatal(err)
	}

	w, err := NewWatcher(Config{
		RootPath:         root,
		Patterns:         []string{"**/*.{go,py}"},
		DebounceDuration: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	waitForChange(t, w) // initial build

	if err := os.Rename(before, after); err != nil {
		t.Fatal(err)
	}
	waitForChange(t, w)

	if err := os.WriteFile(filepath.Join(after, "main.go"), []byte("package other"), 0644); err != nil {
		t.Fatal(err)
	}
	waitForChange(t, w)
}

func TestWatchScopedPatterns(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"src/pkg", "src/vendor/pkg", "other/pkg"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	w, err := NewWatcher(Config{
		RootPath:         root,
		Patterns:         []string{"src/**/*.go"},
		IgnorePatterns:   []string{"src/vendor/**", "**/generated.go"},
		DebounceDuration: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	waitForChange(t, w)

	got := w.fsnWatcher.WatchList()
	slices.Sort(got)
	want := []string{root, filepath.Join(root, "src"), filepath.Join(root, "src/pkg")}
	if !slices.Equal(got, want) {
		t.Fatalf("watch list = %v, want %v", got, want)
	}

	for _, file := range []string{"src/pkg/note.txt", "src/pkg/generated.go"} {
		event := fsnotify.Event{Name: filepath.Join(root, file), Op: fsnotify.Write}
		changed, err := w.handleEvent(event)
		if err != nil {
			t.Fatal(err)
		}
		if changed {
			t.Errorf("unexpected change for %s", file)
		}
	}

	pkg, archived := filepath.Join(root, "src/pkg"), filepath.Join(root, "archived")
	if err := os.Rename(pkg, archived); err != nil {
		t.Fatal(err)
	}
	waitForChange(t, w)
	got = w.fsnWatcher.WatchList()
	slices.Sort(got)
	if !slices.Equal(got, want[:2]) {
		t.Fatalf("after moving pkg out of scope, still watching %v", got)
	}
	if err := os.Rename(archived, pkg); err != nil {
		t.Fatal(err)
	}
	waitForChange(t, w)
	got = w.fsnWatcher.WatchList()
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("after moving pkg back, watching %v, want %v", got, want)
	}
}

func TestIgnoredWritesDoNotDelayBuild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan fsnotify.Event)
		defer close(events)
		w := &Watcher{
			Config:         Config{RootPath: "src", Patterns: []string{"*.go"}, DebounceDuration: time.Second},
			ChangedFilesCn: make(chan struct{}, 1),
			fsnWatcher:     &fsnotify.Watcher{Events: events},
		}
		go w.watch()
		<-w.ChangedFilesCn // initial build
		write := fsnotify.Event{Name: filepath.Join("src", "main.go"), Op: fsnotify.Write}
		events <- write
		time.Sleep(600 * time.Millisecond)
		events <- write
		time.Sleep(600 * time.Millisecond)
		synctest.Wait()
		select {
		case <-w.ChangedFilesCn:
			t.Fatal("matching write did not reset debounce timer")
		default:
		}
		events <- fsnotify.Event{Name: filepath.Join("src", "notes.txt"), Op: fsnotify.Write}
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		select {
		case <-w.ChangedFilesCn:
		default:
			t.Fatal("unmatched write delayed the build")
		}
	})
}
