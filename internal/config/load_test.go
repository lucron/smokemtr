package config

import (
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/check-config.golden")

func sectionNames(cfg *Config) []string {
	var names []string
	for _, s := range cfg.Sections {
		names = append(names, s.Name)
	}
	return names
}

func TestLoadDirectory(t *testing.T) {
	const targets = "*** Targets ***\nprobe = FPing\n+ a\nhost = x\n"
	probes := "*** Probes ***\n+ FPing\n"
	tests := []struct {
		name    string
		files   map[string]string
		want    []string // section names in load order
		wantErr string
	}{
		{
			name: "file named config wins over the others",
			files: map[string]string{
				"d/config":  "*** Probes ***\n+ FPing\n*** Targets ***\nprobe = FPing\n",
				"d/General": "*** General ***\n",
				"d/Targets": "*** Targets ***\nprobe = Nope\n",
			},
			want: []string{"Probes", "Targets"},
		},
		{
			name: "master file order, missing files skipped",
			files: map[string]string{
				"d/Targets":      targets,
				"d/Probes":       probes,
				"d/Database":     "*** Database ***\n",
				"d/General":      "*** General ***\n@include /d/pathnames\n",
				"d/pathnames":    "datadir = /data\n",
				"d/Presentation": "*** Presentation ***\n",
				"d/ignored":      "garbage that is not even valid\n",
			},
			want: []string{"General", "Database", "Presentation", "Probes", "Targets"},
		},
		{
			name: "all seven files",
			files: map[string]string{
				"General": "*** General ***\n", "Alerts": "*** Alerts ***\n", "Database": "*** Database ***\n",
				"Presentation": "*** Presentation ***\n", "Probes": probes, "Slaves": "*** Slaves ***\n", "Targets": targets,
			},
			want: []string{"General", "Alerts", "Database", "Presentation", "Probes", "Slaves", "Targets"},
		},
		{
			name:    "Targets is required",
			files:   map[string]string{"d/General": "*** General ***\n", "d/Probes": probes},
			wantErr: "d/Targets: file does not exist",
		},
		{
			name:    "error in a master file names that file",
			files:   map[string]string{"d/Targets": targets, "d/Probes": "*** Probes ***\n++ x\n"},
			wantErr: "d/Probes:2: subsection",
		},
		{
			name:    "a directory named config does not count",
			files:   map[string]string{"d/config/x": "y", "d/Targets": targets, "d/Probes": probes},
			want:    []string{"Probes", "Targets"},
			wantErr: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := "d"
			if _, ok := tt.files["Targets"]; ok {
				dir = "."
			}
			cfg, err := Load(mapFS(tt.files), dir)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := sectionNames(cfg); !slices.Equal(got, tt.want) {
				t.Errorf("sections = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLoadDirectoryKeepsPathnames(t *testing.T) {
	cfg, err := Load(mapFS(map[string]string{
		"d/General":   "*** General ***\nowner = me\n@include /d/pathnames\n",
		"d/pathnames": "datadir = /data\n",
		"d/Targets":   "*** Targets ***\n",
	}), "d")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.General["datadir"] != "/data" || cfg.General["owner"] != "me" {
		t.Errorf("General = %v", cfg.General)
	}
}

func TestLoadFileAndMissing(t *testing.T) {
	fsys := mapFS(map[string]string{"x/main.conf": "*** Targets ***\n"})
	if _, err := Load(fsys, "x/main.conf"); err != nil {
		t.Error(err)
	}
	if _, err := Load(fsys, "x/nothing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error = %v, want fs.ErrNotExist", err)
	}
}

func TestLoadOS(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// An absolute include names a real path on the host.
	write("config", "*** General ***\n@include "+filepath.Join(dir, "pathnames")+"\n@include sub\n*** Targets ***\n")
	write("pathnames", "datadir = /data\n")
	write("sub", "owner = me\n")

	for name, path := range map[string]string{"absolute directory": dir, "absolute file": filepath.Join(dir, "config")} {
		cfg, err := LoadOS(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cfg.General["datadir"] != "/data" || cfg.General["owner"] != "me" {
			t.Errorf("%s: General = %v", name, cfg.General)
		}
	}

	// Positions and errors show host paths, and relative includes still work.
	write("bad", "*** General ***\n@include missing\n")
	_, err := LoadOS(filepath.Join(dir, "bad"))
	if want := filepath.Join(dir, "bad") + ":2: include: open " + filepath.Join(dir, "missing") + ": no such file or directory"; err == nil || err.Error() != want {
		t.Errorf("error = %v, want %q", err, want)
	}
	write("loop", "@include loop\n")
	_, err = LoadOS(filepath.Join(dir, "loop"))
	if want := filepath.Join(dir, "loop") + ":1: include cycle: " + filepath.Join(dir, "loop") + " -> " + filepath.Join(dir, "loop"); err == nil || err.Error() != want {
		t.Errorf("error = %v, want %q", err, want)
	}
	if _, err := LoadOS(filepath.Join(dir, "nothing")); err == nil || !strings.HasPrefix(err.Error(), "stat "+dir+"/nothing:") {
		t.Errorf("missing: error = %v", err)
	}

	t.Chdir(dir)
	for _, path := range []string{".", "config", "./config"} {
		if _, err := LoadOS(path); err != nil {
			t.Errorf("relative %q: %v", path, err)
		}
	}
	if _, err := LoadOS("missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: error = %v", err)
	}
}
