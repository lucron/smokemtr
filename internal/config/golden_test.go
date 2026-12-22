package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// A complete SmokePing configuration in testdata/config. It is
// loaded from testdata, so its "@include /config/pathnames" resolves to
// testdata/config/pathnames.
func loadSample(t *testing.T) *Config {
	t.Helper()
	cfg, err := Load(os.DirFS("../../testdata"), "config")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSampleGolden(t *testing.T) {
	cfg := loadSample(t)
	var buf bytes.Buffer
	if err := cfg.WriteTree(&buf); err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("..", "..", "testdata", "check-config.golden")
	if *update {
		if err := os.WriteFile(golden, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("tree differs from %s (run: go test ./internal/config -update)\ngot:\n%s", golden, buf.String())
	}
}

func TestSampleWarnings(t *testing.T) {
	cfg := loadSample(t)
	if len(cfg.Warnings) != 0 {
		t.Errorf("warnings: %q", warningTexts(cfg.Warnings))
	}
}

func TestSampleContent(t *testing.T) {
	cfg := loadSample(t)
	if cfg.General["datadir"] != "/data" || cfg.General["owner"] != "Example Network" {
		t.Errorf("General = %v", cfg.General)
	}
	if d := cfg.Database; d.Step != 300 || d.Pings != 20 || len(d.RRAs) != 7 || d.RRAs[1].Fields[2] != "12" {
		t.Errorf("Database = %+v", d)
	}
	if dns := cfg.Probe("DNS"); dns == nil || dns.Pings != 5 || dns.Step != 300 || dns.Vars["lookup"] != "google.com" {
		t.Errorf("DNS probe = %+v", dns)
	}
	det := cfg.Section("Presentation").Child("detail")
	if det == nil || len(det.Rows) != 4 || det.Rows[0].Fields[0] != "Last 3 Hours" || det.Rows[3].Fields[1] != "360d" {
		t.Errorf("Presentation/detail = %+v", det)
	}
	if a := cfg.Section("Alerts").Child("someloss"); a == nil || a.Vars[0].Value != "loss" {
		t.Errorf("Alerts/someloss = %+v", a)
	}
	if v, _ := cfg.Section("Slaves").Get("secrets"); v != "/etc/smokeping/smokeping_secrets" {
		t.Errorf("Slaves secrets = %q", v)
	}
	if r := cfg.Targets.Remark; r != "Welcome to the SmokePing website of Example Network. Here you will learn all about the latency of our network." {
		t.Errorf("remark = %q", r)
	}
	decix := cfg.Target("ISP/decix")
	if decix == nil || decix.Menu != "DE-CIX router" || decix.Host != "198.51.100.105" || decix.Probe.Name != "FPing" || decix.Pings != 20 {
		t.Errorf("ISP/decix = %+v", decix)
	}
	if aws := cfg.Target("AWS"); aws == nil || aws.Menu != "AWS" {
		t.Errorf("AWS = %+v", aws)
	}
	n := 0
	for range cfg.Measured() {
		n++
	}
	if n < 50 {
		t.Errorf("only %d measured targets", n)
	}
}
