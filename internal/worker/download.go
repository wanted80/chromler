package worker

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/wanted80/chromler/internal/model"
)

func (u *updater) get(ctx context.Context, raw string) (io.ReadCloser, error) {
	if u.policy.Err() != nil {
		return nil, stateError()
	}
	origin := model.CanonicalOrigin(raw)
	if d := u.policy.Wait(origin); d > 0 {
		return nil, &model.Error{Code: "SITE_COOLDOWN", Status: 429, Message: "Browser update service is cooling down", RetryAfterMs: &d}
	}
	req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{Transport: u.transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	e := problem("BROWSER_DOWNLOAD_FAILED", "Chrome download service did not return successful content", 502)
	e.UpstreamStatus = resp.StatusCode
	e.RetryAfterMs = model.RetryAfter(resp.Header.Get("Retry-After"))
	challenge := resp.Header.Get("cf-mitigated") == "challenge"
	if challenge {
		e.Code = "SITE_CHALLENGE"
	}
	if err = u.policy.Record(origin, e); err != nil {
		resp.Body.Close()
		return nil, stateError()
	}
	if resp.StatusCode != 200 || challenge {
		resp.Body.Close()
		e.RetryAfterMs = u.policy.Delay(e)
		return nil, e
	}
	return resp.Body, nil
}

// Compare all four numeric Chrome components. The Stable index can lag
// behind an installed browser, including one supplied by the Docker image.
func currentAtLeast(current, available string) bool {
	if !versionPattern.MatchString(current) {
		return false
	}
	a, b := strings.Split(current, "."), strings.Split(available, ".")
	for i := range a {
		left, right := strings.TrimLeft(a[i], "0"), strings.TrimLeft(b[i], "0")
		if len(left) != len(right) {
			return len(left) > len(right)
		}
		if left != right {
			return left > right
		}
	}
	return true
}

func (u *updater) download(parent context.Context, result *updateResult) (installation, error) {
	u.setPhase("downloading")
	ctx, stop := context.WithTimeout(parent, ms(u.cfg.DownloadTimeoutMs))
	defer stop()
	var empty installation
	if _, err := u.w.check(ctx, true); err != nil {
		return empty, err
	}
	data, err := u.get(ctx, "https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json")
	if err != nil {
		return empty, err
	}
	defer data.Close()
	var index struct {
		Channels struct {
			Stable struct {
				Version   string
				Downloads struct {
					Chrome []struct{ Platform, URL string }
				}
			}
		}
	}
	const maxIndex = 2 << 20
	raw, err := io.ReadAll(io.LimitReader(data, maxIndex+1))
	if err != nil || len(raw) > maxIndex || json.Unmarshal(raw, &index) != nil {
		return empty, errors.Join(errors.New("invalid Chrome version index"), err)
	}
	platform := map[string]string{"amd64": "linux64", "arm64": "linux-arm64"}[runtime.GOARCH]
	version := index.Channels.Stable.Version
	validVersion := len(version) <= 64 && versionPattern.MatchString(version)
	if validVersion {
		result.Version = version
	}
	expected := "https://storage.googleapis.com/chrome-for-testing-public/" + version + "/" + platform + "/chrome-" + platform + ".zip"
	found := false
	for _, d := range index.Channels.Stable.Downloads.Chrome {
		if d.Platform == platform && d.URL == expected {
			found = true
		}
	}
	if !found || platform == "" || !validVersion {
		return empty, problem("BROWSER_UNSUPPORTED", "Stable Chrome for Testing has no supported build for this container", 409)
	}
	m := u.read()
	current := m.Active.Version
	if current == "image" {
		u.w.mu.Lock()
		if u.w.browser != nil {
			current, _ = u.w.browser.Runtime()["version"].(string)
		}
		u.w.mu.Unlock()
	}
	if currentAtLeast(current, version) {
		if m.Active.Version != "image" && !usable(m.Active.Path) {
			return empty, errors.New("invalid active browser")
		}
		return m.Active, nil
	}
	for _, slot := range []*installation{m.Previous, m.Staged} {
		if slot != nil && slot.Version == version {
			if !usable(slot.Path) {
				if slot == m.Staged && (m.Previous == nil || m.Previous.Version != version) {
					continue
				}
				return empty, errors.New("invalid installed browser")
			}
			if slot == m.Previous {
				m.Staged = slot
				err = u.save(m)
			}
			return *slot, err
		}
	}
	stage, err := u.prepareStage()
	if err != nil {
		return empty, err
	}
	defer os.RemoveAll(stage)
	archive := filepath.Join(stage, "chrome.zip")
	body, err := u.get(ctx, expected)
	if err != nil {
		return empty, err
	}
	defer body.Close()
	f, err := os.OpenFile(archive, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return empty, err
	}
	n, err := io.Copy(f, io.LimitReader(body, 512<<20+1))
	closeErr := f.Close()
	if err != nil || closeErr != nil || n > 512<<20 {
		return empty, errors.Join(errors.New("failed to download bounded Chrome archive"), err, closeErr)
	}
	if err = unpack(ctx, stage, archive); err != nil {
		return empty, err
	}
	return u.install(ctx, stage, version, platform, m)
}

// Only one update runs at a time. Reclaim abandoned extractions from either
// updater layout before downloading another archive into the same volume.
func (u *updater) prepareStage() (string, error) {
	root, err := u.openRoot()
	if err == nil {
		defer root.Close()
		var entries []fs.DirEntry
		entries, err = fs.ReadDir(root.FS(), ".")
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() && (name == "staging" || strings.HasPrefix(name, "staging-")) {
				err = errors.Join(err, root.RemoveAll(name))
			}
		}
	}
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(u.root, "staging-")
}

// Publish only an extracted, executable browser. The destination may contain
// an orphan from an interrupted staging operation, never an active version.
func (u *updater) install(ctx context.Context, stage, version, platform string, m manifest) (installation, error) {
	var empty installation
	if err := os.Remove(filepath.Join(stage, "chrome.zip")); err != nil {
		return empty, err
	}
	binary := filepath.Join("chrome-"+platform, "chrome")
	if !usable(filepath.Join(stage, binary)) {
		return empty, errors.New("invalid staged browser")
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	root, err := u.openRoot()
	if err != nil {
		return empty, err
	}
	defer root.Close()
	dest := filepath.Join("installations", version)
	if err = root.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return empty, err
	}
	if err = replaceInstallation(root, filepath.Base(stage), dest); err != nil {
		return empty, err
	}
	candidate := installation{version, filepath.Join(u.root, dest, binary)}
	m.Staged = &candidate
	return candidate, u.save(m)
}

func replaceInstallation(root *os.Root, stage, dest string) error {
	if err := root.RemoveAll(dest); err != nil {
		return err
	}
	return root.Rename(stage, dest)
}

func unpack(ctx context.Context, dir, path string) error {
	z, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer z.Close()
	left := int64(2 << 30)
	for _, entry := range z.File {
		if err = ctx.Err(); err != nil {
			return err
		}
		if !filepath.IsLocal(entry.Name) || entry.UncompressedSize64 > uint64(left) {
			return errors.New("invalid browser archive")
		}
		if entry.FileInfo().IsDir() {
			continue
		}
		if !entry.Mode().IsRegular() {
			return errors.New("invalid browser archive entry")
		}
		name := filepath.Join(dir, entry.Name)
		if err = os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		src, err := entry.Open()
		if err != nil {
			return err
		}
		dst, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|entry.Mode().Perm()&0100)
		if err != nil {
			src.Close()
			return err
		}
		size, err := io.Copy(dst, io.LimitReader(src, left+1))
		src.Close()
		end := dst.Close()
		if err != nil || end != nil || size > left {
			return errors.New("invalid or incomplete Chrome archive")
		}
		left -= size
	}
	return nil
}
