package fs

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

// LocalConfig is the storage configuration for local file system
type LocalConfig struct {
	DataDir string `toml:"data_dir"`
}

// Local implements local file storage
type Local struct {
	rootDir      string
	WebUIEnabled bool
	NoListing    bool
}

func NewLocal(rootDir string, webUIEnabled bool, noListing bool) (*Local, error) {
	return &Local{rootDir: rootDir, WebUIEnabled: webUIEnabled, NoListing: noListing}, nil
}

// webUIFiles maps the web UI's request paths to their on-disk locations. They are
// served only when the web UI is enabled.
var webUIFiles = map[string]string{
	"/index.html": "./html/index.html",
	"/index.js":   "./html/index.js",
	"/style.css":  "./html/style.css",
}

// noReaddirFile wraps an open root directory when WebUIEnabled and NoListing are
// both set so http.FileServer can resolve /index.html on "/" without ever
// permitting a directory listing.
type noReaddirFile struct {
	http.File
}

func (noReaddirFile) Readdir(int) ([]os.FileInfo, error) {
	return nil, os.ErrPermission
}

func (l *Local) Open(name string) (http.File, error) {
	if file, ok := webUIFiles[name]; ok && l.WebUIEnabled {
		return os.Open(file)
	}
	path := filepath.Join(l.rootDir, name)
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	// If NoListing is enabled, prevent directory listings by returning 404
	if l.NoListing {
		stat, err := file.Stat()
		if err != nil {
			file.Close()
			return nil, err
		}
		if stat.IsDir() {
			if l.WebUIEnabled && (name == "/" || name == "." || name == "") {
				return noReaddirFile{File: file}, nil
			}
			file.Close()
			return nil, os.ErrNotExist
		}
	}

	return file, nil
}

func (l *Local) Delete(_ctx context.Context, name string) error {
	path := filepath.Join(l.rootDir, name)
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("failed to delete file %s: %w", path, err)
	}
	return nil
}

func (l *Local) Create(_ctx context.Context, name string, reader io.Reader) (int64, error) {
	var (
		logger = log.WithField("name", name)
		path   = filepath.Join(l.rootDir, name)
	)

	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return 0, errors.Wrapf(err, "failed to mkdir: %s", path)
	}

	logger.Infof("creating file: %s", path)
	written, err := l.copyFile(reader, path)
	if err != nil {
		return 0, errors.Wrap(err, "failed to copy file")
	}

	logger.Debugf("written %d bytes", written)
	return written, nil
}

// copyFile writes via WriteFileAtomic so readers (e.g. podcast clients fetching
// episodes or the feed XML) never observe a partially written file.
func (l *Local) copyFile(source io.Reader, destinationPath string) (int64, error) {
	return WriteFileAtomic(destinationPath, source, 0644)
}

func (l *Local) Size(_ctx context.Context, name string) (int64, error) {
	file, err := l.Open(name)
	if err != nil {
		return 0, err
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return 0, err
	}

	return stat.Size(), nil
}
