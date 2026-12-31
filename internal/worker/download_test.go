package worker

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestDownloadStopsAfterPolicyWriteFailure(t *testing.T) {
	u := newTestUpdater(t)
	mirror := filepath.Join(u.root, "download-policy.json.mirror")
	if err := os.Mkdir(mirror, 0700); err != nil {
		t.Fatal(err)
	}
	calls := 0
	u.transport = stubTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	_, err := u.get(t.Context(), first+"/index")
	code(t, err, "STATE_UNAVAILABLE")
	if err := os.Remove(mirror); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{first + "/index", second + "/archive"} {
		_, err := u.get(t.Context(), url)
		code(t, err, "STATE_UNAVAILABLE")
	}
	if calls != 1 {
		t.Fatal("download transport used after persistent policy failed", calls)
	}
}

func TestStableCannotDowngradeActive(t *testing.T) {
	u := newTestUpdater(t)
	n := 0
	u.transport = fakeChrome(t, "159.0.8154.10", &n)
	cmd := command{Command: "update", OutsideWindow: true}
	if _, err := u.update(t.Context(), cmd); err != nil {
		t.Fatal(err)
	}
	active := u.read().Active
	u.transport = fakeChrome(t, "158.0.9999.99", &n)
	if _, err := u.update(t.Context(), cmd); err != nil || n != 1 || u.read().Active != active {
		t.Fatal("regressed on stale index", err)
	}
	if err := os.Remove(active.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := u.update(t.Context(), cmd); err == nil || n != 1 {
		t.Fatal("missing active executable accepted")
	}
}

func TestDownloadRestoresMissingStage(t *testing.T) {
	u := newTestUpdater(t)
	original := u.read().Active
	n := 0
	u.transport = fakeChrome(t, "152.1.2.3", &n)
	staged, err := u.download(t.Context(), &updateResult{})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(staged.Path); err != nil {
		t.Fatal(err)
	}
	again, err := u.download(t.Context(), &updateResult{})
	if err != nil || n != 2 || staged != again || !usable(again.Path) || u.read().Active != original {
		t.Fatalf("repair failed: downloads=%d, candidate=%+v, err=%v", n, again, err)
	}
}

func TestDownloadReclaimsInterruptedStages(t *testing.T) {
	u := newTestUpdater(t)
	orphan, err := os.MkdirTemp(u.root, "staging-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "chrome.zip"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(u.root, "staging")
	if err := os.Mkdir(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(u.root, "other")
	if err := os.Mkdir(keep, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(u.root, "staging-42")
	if err := os.Symlink(keep, link); err != nil {
		t.Fatal(err)
	}
	downloads := 0
	u.transport = fakeChrome(t, "152.1.2.3", &downloads)
	staged, err := u.download(t.Context(), &updateResult{})
	if err != nil || !usable(staged.Path) || u.read().Active.Path != u.image {
		t.Fatalf("replacement failed: %v, %v", err, u.read())
	}
	for _, path := range []string{orphan, legacy} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("interrupted stage was retained: %q, %v", path, err)
		}
	}
	if _, err := os.Stat(link); err != nil {
		t.Fatalf("unrelated directory or symlink changed: %v", err)
	}
}

func TestDownloadRejectsPartialInput(t *testing.T) {
	for _, name := range []string{"oversized index", "trailing index data", "missing stage", "archive collision", "interrupted archive", "index timeout", "archive timeout"} {
		t.Run(name, func(t *testing.T) {
			u := newTestUpdater(t)
			original := u.read().Active
			n := 0
			transport := fakeChrome(t, "151.2.3.4", &n)
			u.transport = stubTransport(func(r *http.Request) (*http.Response, error) {
				response, err := transport.RoundTrip(r)
				if err != nil {
					return nil, err
				}
				if n == 0 {
					switch name {
					case "oversized index":
						response.Body = io.NopCloser(io.MultiReader(response.Body, strings.NewReader(strings.Repeat(" ", 2<<20))))
					case "trailing index data":
						response.Body = io.NopCloser(io.MultiReader(response.Body, strings.NewReader("{}")))
					case "index timeout":
						response.Body = io.NopCloser(iotest.ErrReader(context.DeadlineExceeded))
					}
				} else {
					switch name {
					case "archive collision":
						files, err := filepath.Glob(filepath.Join(u.root, "staging-*"))
						if err != nil || len(files) != 1 {
							t.Fatalf("missing temporary directory: %v, %v", files, err)
						}
						if err := os.Mkdir(filepath.Join(files[0], "chrome.zip"), 0700); err != nil {
							t.Fatal(err)
						}
					case "interrupted archive":
						response.Body = io.NopCloser(io.MultiReader(response.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
					case "archive timeout":
						response.Body = io.NopCloser(io.MultiReader(response.Body, iotest.ErrReader(context.DeadlineExceeded)))
					}
				}
				return response, nil
			})
			if name == "missing stage" {
				u.root = filepath.Join(u.root, "missing")
			}
			_, err := u.update(t.Context(), command{Command: "update", DownloadOnly: true})
			if strings.HasSuffix(name, " timeout") {
				code(t, err, "BROWSER_DOWNLOAD_TIMEOUT")
				again, err := newUpdater(u.w, u.root)
				if err != nil || again.snapshot()["lastError"] != "BROWSER_DOWNLOAD_TIMEOUT" {
					t.Fatal("download timeout was not retained", err)
				}
			} else {
				code(t, err, "BROWSER_UPDATE_FAILED")
			}
			files, err := filepath.Glob(filepath.Join(u.root, "staging-*"))
			if err != nil || len(files) > 0 || u.read().Staged != nil || u.read().Active != original {
				t.Fatalf("interrupted download left state behind: %v, %+v", files, u.read())
			}
			if strings.Contains(name, "index") && n != 0 {
				t.Fatal("downloaded an archive using a malformed index")
			}
		})
	}
}

func TestUnpackInvalidEntries(t *testing.T) {
	for _, name := range []string{"not a directory", "unsupported method", "bad checksum"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if name == "not a directory" {
				if err := os.WriteFile(filepath.Join(dir, "bin"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			var buf bytes.Buffer
			writer := zip.NewWriter(&buf)
			// Generate a locally inconsistent entry without invoking unzip or a browser.
			h := zip.FileHeader{Name: "bin/chrome", CRC32: 1, CompressedSize64: 7, UncompressedSize64: 7}
			h.SetMode(0700)
			if name == "unsupported method" {
				h.Method = 0xffff
			}
			f, err := writer.CreateRaw(&h)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.Write([]byte("fixture")); err != nil {
				t.Fatal(err)
			}
			if err = writer.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "candidate.zip")
			if err = os.WriteFile(path, buf.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			err = unpack(t.Context(), dir, path)
			if err == nil || name == "unsupported method" && !errors.Is(err, zip.ErrAlgorithm) {
				t.Fatalf("invalid entry: %v", err)
			}
		})
	}
}

func TestInstallRequiresCompleteStage(t *testing.T) {
	u := newTestUpdater(t)
	m := u.read()
	stage, err := os.MkdirTemp(u.root, "staging-")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.install(t.Context(), stage, "150.0.0.1", "linux64", m); !os.IsNotExist(err) {
		t.Fatalf("missing archive: %v", err)
	}
	dir := filepath.Join(stage, "chrome-linux64")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "chrome"), []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []string{"canceled", "missing image"} {
		if err = os.WriteFile(filepath.Join(stage, "chrome.zip"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		if test == "canceled" {
			cancel()
		} else {
			u.image = filepath.Join(u.root, "missing")
		}
		_, err = u.install(ctx, stage, "150.0.0.1", "linux64", m)
		cancel()
		if err == nil || test == "canceled" && !errors.Is(err, context.Canceled) || u.read().Staged != nil {
			t.Fatalf("unexpected installation result: %v %+v", err, u.read())
		}
	}
}

func TestInstallStaysWithinManagedStorage(t *testing.T) {
	u := newTestUpdater(t)
	root, err := u.openRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	other := t.TempDir()
	version := "157.2.3.4"
	keep := filepath.Join(other, version)
	if err = os.Mkdir(keep, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(other, filepath.Join(u.root, "installations")); err != nil {
		t.Fatal(err)
	}
	if err = replaceInstallation(root, "missing-stage", filepath.Join("installations", version)); err == nil {
		t.Fatal("allowed browser replacement outside the installation root")
	}
	u.prune(u.read())
	if _, err = os.Stat(keep); err != nil || u.snapshot()["lastError"] != "BROWSER_CLEANUP_FAILED" {
		t.Fatalf("cleanup escaped root or was not reported: %v, %+v", err, u.snapshot())
	}
}

func TestInstallCannotRenameStageIntoItself(t *testing.T) {
	u := newTestUpdater(t)
	dir := filepath.Join(u.root, "staging-fixture")
	if err := os.MkdirAll(filepath.Join(dir, "chrome-linux64"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "chrome-linux64", "chrome"), []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "chrome.zip"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Both paths are inside the test volume. Renaming a directory into
	// one of its own children must leave the active manifest unchanged.
	if err := os.Symlink(filepath.Base(dir), filepath.Join(u.root, "installations")); err != nil {
		t.Fatal(err)
	}
	m := u.read()
	_, err := u.install(t.Context(), dir, "156.0.0.1", "linux64", m)
	if err == nil || u.read() != m {
		t.Fatalf("staging rename published an invalid manifest: %v, %#v", err, u.read())
	}
}
