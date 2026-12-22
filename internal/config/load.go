package config

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// dirFiles are read in this order when a directory has no file named "config",
// like the master file of the linuxserver SmokePing image. Only Targets is
// required.
var dirFiles = []string{"General", "Alerts", "Database", "Presentation", "Probes", "Slaves", "Targets"}

// Load reads the configuration at name in fsys (an fs.FS path, no leading
// slash). If name is a directory, its file "config" is loaded; without one,
// the files General, Alerts, Database, Presentation, Probes, Slaves and
// Targets of the directory are loaded in this order. Absolute @include paths
// are resolved from the root of fsys.
//
// On error Load returns no Config, so the warnings found so far are lost.
func Load(fsys fs.FS, name string) (*Config, error) {
	return load(fsys, name, nil)
}

func load(fsys fs.FS, name string, show func(string) string) (*Config, error) {
	p := newParser(fsys, show)
	if err := parseTree(p, fsys, name); err != nil {
		return nil, p.fsError(err)
	}
	return build(p.sections, p.warnings)
}

// LoadOS loads a configuration from the operating system's file system.
func LoadOS(name string) (*Config, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return nil, err
	}
	rel := strings.TrimLeft(filepath.ToSlash(abs), "/")
	if rel == "" {
		rel = "."
	}
	return load(os.DirFS("/"), rel, func(n string) string { return filepath.Join("/", n) })
}

func parseTree(p *parser, fsys fs.FS, name string) error {
	info, err := fs.Stat(fsys, name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return p.file(name, Pos{})
	}
	main := path.Join(name, "config")
	if fi, err := fs.Stat(fsys, main); err == nil && !fi.IsDir() {
		return p.file(main, Pos{})
	}
	for _, f := range dirFiles {
		file := path.Join(name, f)
		if f != "Targets" {
			if _, err := fs.Stat(fsys, file); errors.Is(err, fs.ErrNotExist) {
				continue
			}
		}
		if err := p.file(file, Pos{}); err != nil {
			return err
		}
	}
	return nil
}
