package model

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func BenchmarkPolicySave(b *testing.B) {
	for _, n := range []int{1, 100} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			p, err := NewPolicy(filepath.Join(b.TempDir(), "sites.json"), 0, 60000, 60000)
			if err != nil {
				b.Fatal(err)
			}
			origins := make([]string, n)
			for i := range origins {
				origins[i] = fmt.Sprintf("https://site%d.example", i)
			}
			if err := p.Cooldown(origins, 3600000, "fixture"); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if err := p.Cooldown(origins[:1], 3600000, "fixture"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestPolicyCopiesSurviveFailedPrimaryWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sites.json")
	p, err := NewPolicy(path, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Force the rename of the primary file to fail after the mirror commits.
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	const origin = "https://catalog.example"
	err = p.Cooldown([]string{origin}, 60000, "server-cooldown")
	if err == nil || p.Err() != err || p.Record(origin, nil) != err {
		t.Fatal("a failed primary write must stop further jobs")
	}
	sites, _ := p.Snapshot(1)
	want := fmt.Sprintf(`{"sites":{"%s":{"retryAt":%d,"nextAt":0,"reason":"server-cooldown"}},"version":2}`+"\n", origin, sites[origin].RetryAt)
	mirror, err := os.ReadFile(path + ".mirror")
	if err != nil || string(mirror) != want {
		t.Fatal("mirror did not persist the version 2 state", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	restored, err := NewPolicy(path, 0, 0, 0)
	if err != nil || !restored.Cooling(origin) {
		t.Fatal("missing cooldown after restart", err)
	}
	primary, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(primary, mirror) {
		t.Fatal("restored primary differs from the mirror", err)
	}
}

func TestLargePolicySave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sites.json")
	p, err := NewPolicy(path, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	origins := make([]string, 1000)
	for i := range origins {
		origins[i] = fmt.Sprintf("https://site%d.example", i)
	}
	if err := p.Cooldown(origins, 60000, "server-cooldown"); err != nil {
		t.Fatal(err)
	}
	if p.encoded.Cap() > 64<<10 {
		t.Fatal("large serialization buffer retained")
	}
	restored, err := NewPolicy(path, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, count := restored.Snapshot(1); count != len(origins) {
		t.Fatal("large policy was truncated", count)
	}
}

func TestMirrorAndExhaustionSurviveRestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state", "sites.json")
	origin := "https://catalog.example"
	now := time.Now().UnixMilli()
	write := func(path string, d int64, reason string) {
		t.Helper()
		if err := WriteAtomic(path, map[string]any{"version": 2, "sites": map[string]Site{origin: {now + d, now + 1, reason}}}); err != nil {
			t.Fatal(err)
		}
	}
	write(file, 30000, exhausted)
	write(file+".mirror", 120000, "server-cooldown")
	for i := 0; i < 2; i++ {
		p, err := NewPolicy(file, 0, 60000, 60000)
		if err != nil {
			t.Fatal(err)
		}
		if err = p.Record(origin, nil); err != nil {
			t.Fatal(err)
		}
		if p.Deadline(origin) != now+120000 || !p.Cooling(origin) {
			t.Fatal("lost the longest active stop")
		}
		if err = os.Remove(file + ".mirror"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, []byte(`{"version":2,"sites":{"https://catalog.example":{"retryAt":0}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewPolicy(file, 0, 0, 0); err == nil {
		t.Fatal("discarded broken policy")
	}
}
func TestRetryDelays(t *testing.T) {
	if RetryAfter("not a date") != nil || RetryAfter("-1") != nil || *RetryAfter("999999999999999999999999999") != MaxSafeInteger {
		t.Fatal("unsafe delay")
	}
	if d := RetryAfter(time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)); d == nil || *d < 3598000 {
		t.Fatal("failed HTTP date")
	}
	p, _ := NewPolicy("", 0, 70000, 90000)
	e := &Error{Code: "SITE_CHALLENGE", UpstreamStatus: 429, RetryAfterMs: RetryAfter("75")}
	if d := p.Delay(e); d == nil || *d != 90000 {
		t.Fatal("challenge delay lost")
	}
	e.RetryAfterMs = RetryAfter("120")
	if d := p.Delay(e); d == nil || *d != 120000 {
		t.Fatal("server delay lost")
	}
}

func TestTimedCooldownReasons(t *testing.T) {
	p, _ := NewPolicy("", 10000, 50000, 60000)
	if RetryAfter("  ") != nil || p.Delay(&Error{Message: "ok"}) != nil || (&Error{Message: "failure"}).Error() != "failure" {
		t.Fatal("unexpected empty delay or message")
	}
	for name, e := range map[string]*Error{
		"rate-limited":    {UpstreamStatus: 429},
		"challenge":       {Code: "SITE_CHALLENGE"},
		"server-cooldown": {RetryAfterMs: RetryAfter("100")},
		"paced":           nil,
	} {
		if err := p.Record(name, e); err != nil {
			t.Fatal(err)
		}
		sites, _ := p.Snapshot(10)
		if p.Wait(name) < 9000 || p.Deadline(name) != 0 || name != "paced" && sites[name].Reason != name {
			t.Fatal(sites)
		}
	}
	if sites, count := p.Snapshot(2); len(sites) != 2 || count != 3 {
		t.Fatal(sites, count)
	}
	now := time.Now().UnixMilli()
	if err := p.Mirror(map[string]int64{"future": now + 120000, "past": now - 1000}); err != nil {
		t.Fatal(err)
	}
	if err := p.Cooldown([]string{"future", "new"}, 60000, "retry"); err != nil {
		t.Fatal(err)
	}
	if p.Deadline("future") != now+120000 || p.Wait("past") != 0 || p.Wait("new") < 59000 {
		t.Fatal("deadline lost")
	}
	if err := p.Cooldown([]string{"expired"}, 0, "retry"); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.sites["expired"]; ok {
		t.Fatal("expired state retained")
	}
}

func TestAtomicWriteAndCorruptPersistence(t *testing.T) {
	dir := t.TempDir()
	file := dir + "/state"
	if err := WriteAtomic(file, "ok"); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{WriteAtomic(file, make(chan int)), WriteAtomic(file+"/child", 1), WriteAtomic(dir, 1), WriteAtomic("/proc/self/invalid-chromler-file", 1)} {
		if err == nil {
			t.Fatal("invalid write succeeded")
		}
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "\"ok\"\n" {
		t.Fatal("previous state changed", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("temporary files leaked", err)
	}
	if _, err := NewPolicy(dir, 0, 0, 0); err == nil {
		t.Fatal("accepted directory")
	}
	for _, bad := range []string{"{}", `{"version":2,"sites":{"https://a.example":{"retryAt":null,"nextAt":0,"reason":""}}}`, `{"version":2,"sites":{"https://a.example":{"retryAt":-1,"nextAt":0,"reason":""}}}`} {
		if err := os.WriteFile(file, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewPolicy(file, 0, 0, 0); err == nil {
			t.Fatal("invalid policy accepted")
		}
	}
	p, _ := NewPolicy("", 0, 0, 0)
	p.path = file + "/child"
	err := p.Record("a", nil)
	p.path = ""
	if err == nil || p.Err() != err || p.Record("b", nil) != err {
		t.Fatal("write failure must stop subsequent jobs")
	}
}

func TestLegacyResourceCooldownsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sites")
	until := time.Now().UnixMilli() + 60000
	// Version 2 used the browser's URL.origin for embedded resources.
	for suffix, origin := range map[string]string{"": "https://cdn_assets.example", ".mirror": "https://[::ffff:c000:201]"} {
		data := fmt.Sprintf(`{"version":2,"sites":{%q:{"retryAt":%d,"nextAt":0,"reason":"server-cooldown"}}}`, origin, until)
		if err := os.WriteFile(path+suffix, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		p, err := NewPolicy(path, 0, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		sites, count := p.Snapshot(10)
		for _, raw := range []string{"https://cdn_assets.example/a.js", "https://[::ffff:192.0.2.1]/image"} {
			key := CanonicalOrigin(raw)
			if count != 2 || !p.Cooling(key) || sites[key].RetryAt != until {
				t.Fatalf("lost cooldown for %s: %+v", raw, sites)
			}
		}
	}
}

func TestPolicyRejectsNonCanonicalOrigins(t *testing.T) {
	dir := t.TempDir()
	file := dir + "/sites"
	for _, origin := range []string{
		"", "https://CATALOG.example", "http://catalog.example:80", "https://catalog.example:443",
		"https://user@catalog.example", "https://catalog.example/path", "data:bad", "https://%zz",
		"https://catalog.example:0443", "https://[0:0:0:0:0:0:0:1]", "https://bücher.example", "https://catalog.example:65536",
	} {
		for _, suffix := range []string{"", ".mirror"} {
			path := filepath.Join(t.TempDir(), "sites")
			bad := fmt.Sprintf(`{"version":2,"sites":{%q:{"retryAt":%d,"nextAt":0,"reason":"origin-recovery-exhausted"}}}`, origin, time.Now().UnixMilli()+60000)
			if err := os.WriteFile(path+suffix, []byte(bad), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := NewPolicy(path, 0, 0, 0); err == nil {
				t.Fatal("unusable cooldown key accepted", origin)
			}
			if data, err := os.ReadFile(path + suffix); err != nil || string(data) != bad {
				t.Fatal("rewrote invalid state", origin, suffix, err)
			}
			if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
				t.Fatal("mirrored invalid state", origin, err)
			}
		}
	}

	// A read-only filesystem may contain valid state but deny mirror repairs.
	if err := WriteAtomic(file, map[string]any{"version": 2, "sites": map[string]Site{}}); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := NewPolicy(fmt.Sprintf("/proc/self/fd/%d", f.Fd()), 0, 0, 0); err == nil {
		t.Fatal("could not restore mirror yet policy was accepted")
	}
}

func TestDirectoryDurabilityFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := syncDirectory(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := syncDirectory(dir); !os.IsNotExist(err) {
		t.Fatal("lost the directory but reported durable state", err)
	}
}
