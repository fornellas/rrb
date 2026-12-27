package watcher

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/fsnotify/fsnotify"
)

type Config struct {
	RootPath         string
	Patterns         []string
	IgnorePatterns   []string
	DebounceDuration time.Duration
}

type Watcher struct {
	Config         Config
	ChangedFilesCn chan struct{}
	ErrorsCn       chan error
	fsnWatcher     *fsnotify.Watcher
	dirPatterns    []string
	watchedDirs    map[string]bool
}

func NewWatcher(cfg Config) (*Watcher, error) {
	var err error

	if !filepath.IsAbs(cfg.RootPath) {
		cfg.RootPath, err = filepath.Abs(cfg.RootPath)
		if err != nil {
			return nil, fmt.Errorf("filepath.Abs: %s", err.Error())
		}
	}
	cfg.RootPath = filepath.Clean(cfg.RootPath)

	for _, pattern := range append(cfg.Patterns, cfg.IgnorePatterns...) {
		if !doublestar.ValidatePattern(filepath.ToSlash(pattern)) {
			return nil, fmt.Errorf("invalid pattern: %v", pattern)
		}
	}

	w := &Watcher{
		Config:         cfg,
		ChangedFilesCn: make(chan struct{}),
		ErrorsCn:       make(chan error),
		dirPatterns:    directoryPatterns(cfg.Patterns),
		watchedDirs:    make(map[string]bool),
	}
	w.fsnWatcher, err = fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("NewWatcher: %s", err.Error())
	}

	if err = w.addRecursively(w.Config.RootPath); err != nil {
		if closeErr := w.fsnWatcher.Close(); closeErr != nil {
			logrus.Errorf("Watcher.Close(): %s", closeErr.Error())
		}
		return nil, err
	}

	// TODO cancellation context
	go w.watch()

	return w, nil
}

// A pattern such as src/**/*.go needs watches on src and its descendants,
// as well as their parents to catch new and renamed directories.
func directoryPatterns(patterns []string) []string {
	var dirs []string
	for _, pattern := range patterns {
		for p := filepath.ToSlash(pattern); p != "." && p != "/"; p = path.Dir(p) {
			// A slash inside a brace alternative can split a valid pattern.
			// In that case only filter on the complete path of each event.
			if !doublestar.ValidatePattern(p) {
				return []string{"**"}
			}
			dirs = append(dirs, p)
		}
	}
	return dirs
}

func (w *Watcher) addRecursively(path string) error {
	if err := filepath.WalkDir(path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == w.Config.RootPath {
				return fmt.Errorf("failed to list root directory: %s", err)
			}
			logrus.Debugf("failed to list: %s", err)
			return nil
		}

		if !d.IsDir() {
			return nil
		}

		if path != w.Config.RootPath && (!w.match(w.dirPatterns, path) || w.match(w.Config.IgnorePatterns, path)) {
			logrus.Debugf("ignoring: %s", path)
			return filepath.SkipDir
		}

		if err := w.fsnWatcher.Add(path); err != nil {
			if path == w.Config.RootPath {
				return fmt.Errorf("failed to watch root %s: %s", path, err)
			}
			logrus.Errorf("failed to watch %s: %s", path, err)
			return nil
		}
		w.watchedDirs[path] = true
		logrus.Debugf("watching: %s", path)

		return nil
	}); err != nil {
		return err
	}
	return nil
}

func isNewDirectory(event fsnotify.Event) (bool, error) {
	if !(event.Has(fsnotify.Create) || event.Has(fsnotify.Chmod)) {
		return false, nil
	}
	fileInfo, err := os.Stat(event.Name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return fileInfo.IsDir(), nil
}

func (w *Watcher) match(patterns []string, name string) bool {
	rel, err := filepath.Rel(w.Config.RootPath, name)
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	for _, pattern := range patterns {
		if doublestar.MatchUnvalidated(strings.TrimPrefix(filepath.ToSlash(pattern), "/"), rel) {
			return true
		}
	}
	return false
}

func (w *Watcher) removeWatch(name string) error {
	err := w.fsnWatcher.Remove(name)
	if errors.Is(err, fsnotify.ErrNonExistentWatch) || errors.Is(err, fs.ErrNotExist) {
		return nil // fsnotify may already have removed the watch
	}
	return err
}

func (w *Watcher) forgetDirectory(name string) error {
	prefix := name + string(filepath.Separator)
	for dir := range w.watchedDirs {
		if dir == name || strings.HasPrefix(dir, prefix) {
			delete(w.watchedDirs, dir)
			if err := w.removeWatch(dir); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *Watcher) handleEvent(event fsnotify.Event) (bool, error) {
	// A moved directory can no longer be identified with Stat at its old path.
	if (event.Has(fsnotify.Rename) || event.Has(fsnotify.Remove)) && w.watchedDirs[event.Name] {
		return true, w.forgetDirectory(event.Name)
	}
	dir, err := isNewDirectory(event)
	if err != nil {
		return false, err
	}
	// Windows keeps watches on moved directories. The new name can be
	// outside the configured patterns, so detach before matching it again.
	if runtime.GOOS == "windows" && dir && event.Has(fsnotify.Create) {
		if err := w.removeWatch(event.Name); err != nil {
			return false, err
		}
	}
	if w.match(w.Config.IgnorePatterns, event.Name) {
		return false, nil
	}
	if dir {
		if err := w.addRecursively(event.Name); err != nil {
			return false, err
		}
		return w.watchedDirs[event.Name], nil
	}
	return w.match(w.Config.Patterns, event.Name) || w.match(w.Config.Patterns, filepath.Dir(event.Name)), nil
}

func (w *Watcher) watch() {
	timer := time.NewTimer(0) // initial build
	defer timer.Stop()
	for {
		select {
		// TODO cancellation contexts
		case event, ok := <-w.fsnWatcher.Events:
			if !ok { // Channel was closed (i.e. Watcher.Close() was called).
				return
			}
			logrus.Tracef("event: %v", event)
			changed, err := w.handleEvent(event)
			if err != nil {
				w.ErrorsCn <- err
			} else if changed {
				logrus.Infof("Changed: %s (%s)", event.Name, event.Op)
				timer.Reset(w.Config.DebounceDuration)
			}
		case <-timer.C:
			w.ChangedFilesCn <- struct{}{}
		case err, ok := <-w.fsnWatcher.Errors:
			if !ok { // Channel was closed (i.e. Watcher.Close() was called).
				return
			}
			w.ErrorsCn <- err
		}
	}
}

func (w *Watcher) Close() error {
	// TODO cancellation context for watch
	return w.fsnWatcher.Close()
}
