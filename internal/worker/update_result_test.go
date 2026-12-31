package worker

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
)

func TestBrowserUpdateResultAcrossRestarts(t *testing.T) {
	u := newTestUpdater(t)
	ctx := t.Context()
	const version = "159.0.8154.112"
	const failure = "BROWSER_WEBGL_FAILED"
	downloads := 0
	u.transport = fakeChrome(t, version, &downloads)
	cmd := command{Command: "update", OutsideWindow: true}
	compatible := u.compatible
	u.compatible = func(context.Context, config.Browser, model.Country) error {
		return problem(failure, "private fixture detail", 503)
	}
	_, err := u.update(ctx, cmd)
	code(t, err, failure)
	raw, err := os.ReadFile(filepath.Join(u.root, "last-update.json"))
	if err != nil || strings.Contains(string(raw), "private fixture detail") {
		t.Fatal("missing or unsafe update result", err)
	}
	retry, err := newUpdater(u.w, u.root)
	if err != nil {
		t.Fatal(err)
	}
	u.w.updates = retry
	status, err := u.w.dispatch(ctx, command{Command: "status"})
	if err != nil || status["lastError"] != failure || retry.executable() != u.image || retry.read().Staged == nil {
		t.Fatal("lost rollback state", status, err)
	}
	last := status["lastUpdate"].(object)
	if last["operation"] != "update" || last["version"] != version || last["errorCode"] != failure ||
		!strings.Contains(last["reason"].(string), "WebGL") || last["finishedAt"].(int64) <= 0 {
		t.Fatal(last)
	}
	retry.transport = u.transport
	retry.compatible = func(ctx context.Context, b config.Browser, c model.Country) error {
		if retry.snapshot()["lastError"] != failure {
			t.Fatal("retry cleared the failure before completing")
		}
		return compatible(ctx, b, c)
	}
	reply, err := retry.update(ctx, cmd)
	if err != nil || reply["lastError"] != nil || downloads != 1 {
		t.Fatal("retry did not reuse the candidate", reply, err)
	}
	fresh, err := newUpdater(u.w, u.root)
	if err != nil || fresh.read().Active.Version != version || fresh.snapshot()["lastError"] != nil ||
		fresh.lastUpdate.Version != version || fresh.lastUpdate.ErrorCode != "" {
		t.Fatal("successful activation did not replace the failure", err)
	}
}

func TestBrowserUpdateResultStorage(t *testing.T) {
	u := newTestUpdater(t)
	path := filepath.Join(u.root, "last-update.json")
	if u.snapshot()["lastUpdate"] != nil {
		t.Fatal("unexpected result on an empty volume")
	}
	u.w.cfg.BrowserUpdates.OnFirstStart = true
	_, err := u.update(t.Context(), command{Command: "rollback", OutsideWindow: true})
	code(t, err, "NO_PREVIOUS_BROWSER")
	again, err := newUpdater(u.w, u.root)
	if err != nil || !again.firstStartPending || again.lastUpdate.Operation != "rollback" {
		t.Fatal("an unsuccessful command consumed the initial update", err)
	}
	for _, invalid := range []string{
		"{}", `{"formatVersion":2,"operation":"update","finishedAt":12}`,
		`{"formatVersion":1,"operation":"update","finishedAt":12,"version":"invalid"}`,
		`{"formatVersion":1,"operation":"scheduled","finishedAt":12,"errorCode":"private text"}`,
	} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := newUpdater(u.w, u.root); err == nil {
			t.Fatal("accepted invalid update result")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	u.transport = fakeChrome(t, "158.0.8127.107", new(int))
	_, err = u.update(t.Context(), command{Command: "update", DownloadOnly: true})
	code(t, err, "BROWSER_STATUS_WRITE_FAILED")
	if u.snapshot()["lastError"] != "BROWSER_STATUS_WRITE_FAILED" || u.read().Staged == nil || u.executable() != u.image {
		t.Fatal("status write failure changed the selection", u.snapshot())
	}
}

func TestDownloadFailurePreservesTargetWithoutProviderDetails(t *testing.T) {
	u := newTestUpdater(t)
	const version = "159.0.8154.112"
	const failure = "UPSTREAM_TIMEOUT"
	release := fakeChrome(t, version, new(int))
	u.transport = stubTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "storage.googleapis.com" {
			return nil, problem(failure, "private transport detail", 503)
		}
		return release.RoundTrip(r)
	})
	_, err := u.update(t.Context(), command{Command: "update", DownloadOnly: true})
	code(t, err, failure)
	again, err := newUpdater(u.w, u.root)
	if err != nil {
		t.Fatal(err)
	}
	result := again.snapshot()["lastUpdate"].(object)
	if result["operation"] != "download" || result["version"] != version || result["errorCode"] != failure ||
		result["reason"] != "The browser operation failed" || again.read().Staged != nil {
		t.Fatal(result)
	}
}
