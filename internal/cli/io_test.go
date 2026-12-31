package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func withBrokenOutput(t *testing.T, run func()) {
	t.Helper()
	closed, err := os.Open(os.DevNull)
	check(t, err)
	defer closed.Close()
	previous := os.Stdout
	defer func() { os.Stdout = previous }()
	os.Stdout = closed
	run()
}

func TestOutputFailures(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.write("worker-running", "")
	f.write("dashboard", sampleSnapshot)
	withBrokenOutput(t, func() {
		f.fail("status")
		f.fail("config", "list")
	})
	// Fail after a top-level row has made it to the pipe.
	reader, writer := io.Pipe()
	defer writer.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer reader.Close()
		_, _ = reader.Read(make([]byte, 128))
	}()
	schema := object{"properties": object{"one": object{"properties": object{"two": object{}}}}}
	if err := listKeys(writer, schema, ""); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal("nested write failure ignored")
	}
	<-done
}

func TestMalformedAndEmptyInputs(t *testing.T) {
	if _, err := readCredential(iotest.ErrReader(io.ErrUnexpectedEOF)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("truncated read accepted")
	}
	if _, err := readCredential(strings.NewReader("")); ExitCode(err) != 2 {
		t.Fatal("empty credentials accepted")
	}
	if _, err := editConfig([]byte("{}"), "debug.enabled", make(chan bool), false); err == nil {
		t.Fatal("bad JSON edited the source")
	}
	f := newFixture(t)
	f.install()
	f.write("deployment/config.schema.json", `{"properties":{"futureSetting":{"type":"boolean"}}}`)
	f.fail("config", "get", "futureSetting")
	f.write("deployment/config.schema.json", `{"properties":{}}`)
	p, err := f.project("")
	check(t, err)
	if err := f.operate(p, options{cmd: "not-a-command"}); ExitCode(err) != 2 {
		t.Fatal("unrecognized command accepted")
	}
	if err := printSetting([]byte("{"), "debug.enabled"); err == nil {
		t.Fatal("unreadable configuration accepted")
	}
	f.write("release", string([]byte{0xff}))
	if _, _, err := latestRelease(); ExitCode(err) != 5 {
		t.Fatal("non-UTF8 metadata accepted")
	}
}

func TestInstallerRetainsSettingsOnValidationAndWriteErrors(t *testing.T) {
	f := newFixture(t)
	f.write("bundle/.env.example", "CHROMLER_IMAGE=a\nCHROMLER_IMAGE=b\n")
	f.fail(f.installArgs("fixture")...)
	if exists(f.path(".env")) {
		t.Fatal("published duplicate image selection")
	}
	f.write("bundle/.env.example", "CHROMLER_IMAGE=fixture\nHTTP_WIREGUARD_CONFIG=\n")
	f.install()
	original := f.read("deployment/config.jsonc")
	malformed := object{"vpns": json.RawMessage("{")}
	if err := f.writeConfiguration(malformed, credentials{}); err == nil {
		t.Fatal("saved malformed configuration")
	}
	if err := writeJSON(f.path("config.jsonc"), malformed, 0644); err == nil {
		t.Fatal("overwrote a file despite JSON serialization failure")
	}
	o := installOptions{provider: "airvpn", country: "Netherlands", httpProvider: "disabled", httpCountry: "Sweden"}
	if err := f.writeConfiguration(o.initialConfiguration(), credentials{browser: []byte(f.read("provider.conf"))}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("reused a preexisting credentials directory: %v", err)
	}
	if f.read("deployment/config.jsonc") != original {
		t.Fatal("earlier configuration was lost")
	}
	f.remove("deployment/config.jsonc")
	f.fail("update", "fixture")
	f.fail("config", "show", "--effective")
	f.absent(" stop ")
}

func TestMissingParentFailsBeforePublication(t *testing.T) {
	f := newFixture(t)
	d := deployment{filepath.Join(f.root, "provider.conf", "deployment")}
	if _, err := d.preflight(); err == nil {
		t.Fatal("file parent accepted")
	}
	stage := t.TempDir()
	tx := transaction{stage: stage}
	if err := tx.commit(d, deployment{t.TempDir()}, f.bin, false); err == nil || exists(filepath.Join(f.bin, receipt)) {
		t.Fatal("published a launcher with a failed destination")
	}
	d = deployment{filepath.Join(f.root, "missing", "deployment")}
	if _, err := d.binDirectory(f.bin, false); err == nil {
		t.Fatal("did not detect a missing parent directory")
	}
}

func TestDeletedWorkingDirectory(t *testing.T) {
	f := newFixture(t)
	wd := t.TempDir()
	t.Chdir(wd)
	check(t, os.Remove(wd))
	if _, err := resolveDeployment(".", false, os.Executable); err == nil {
		t.Fatal("accepted a deleted working directory")
	}
	if _, err := f.binDirectory("bin", false); err == nil {
		t.Fatal("relative bin in deleted working directory")
	}
	f.fail("install", "--non-interactive", "--wireguard", filepath.Join(f.root, "provider.conf"), "--bin-dir", f.bin, "--build", ".")
}

func TestInstallerRejectsInvalidMetadata(t *testing.T) {
	f := newFixture(t)
	f.install()
	f.remove("deployment/.chromler-bin")
	check(t, os.Mkdir(f.path(".chromler-bin"), 0700))
	if _, err := f.binDirectory("", true); err == nil {
		t.Fatal("non-file launcher metadata accepted")
	}
	f.remove("deployment/.chromler-executable")
	check(t, os.Mkdir(f.path(".chromler-executable"), 0700))
	if err := f.checkLauncher(f.bin, nil); err == nil {
		t.Fatal("non-file launcher copy accepted")
	}
	if _, _, err := record(f.dir); err == nil {
		t.Fatal("directory accepted as deployment record")
	}
}
