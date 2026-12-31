package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
)

// Exercise the real SDK, including API negotiation, against a private socket.
// Simulate only the deployment resources and its empty ownership volume.
func (f fixture) engine() {
	t := f.t
	t.Helper()
	t.Setenv("DOCKER_CONTEXT", "fixture")
	t.Setenv("DOCKER_HOST", "unix:///wrong-context")
	t.Setenv("DOCKER_API_VERSION", "")
	// Keep the socket path short even in deeply nested subtests.
	dir, err := os.MkdirTemp("", "engine-")
	check(t, err)
	t.Cleanup(func() { _ = os.Remove(dir) })
	socket := filepath.Join(dir, "docker.sock")
	t.Setenv("ENGINE_SOCKET", socket)
	listener, err := net.Listen("unix", socket)
	check(t, err)
	has := func(name string) bool { return exists(filepath.Join(f.root, name)) }
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" && r.Method != "HEAD" && !(r.Method == "POST" && r.URL.Path == "/v1.50/volumes/create") {
			t.Errorf("unexpected mutation %s", r.Method)
		}
		if r.URL.Path == "/_ping" {
			w.Header().Set("API-Version", "1.50")
			w.WriteHeader(200)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/v1.50")
		if has("fail" + strings.ReplaceAll(path, "/", "-")) {
			http.Error(w, "private error", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		labels := func(service string) map[string]string {
			return map[string]string{composeProject: "fixture", composeDirectory: f.dir, serviceLabel: service, "secret": "NEVER-PRINT"}
		}
		enc := json.NewEncoder(w)
		switch path {
		case "/containers/json":
			if r.URL.Query().Get("all") != "1" || !strings.Contains(r.URL.Query().Get("filters"), composeProject) {
				t.Error("unscoped list")
			}
			var items []object
			for _, name := range []string{"worker", "vpn", "http-vpn", "vpn-config"} {
				if !has(name+"-running") && !(name == "vpn-config" && has("legacy-container")) {
					continue
				}
				fields := labels(name)
				if has("foreign") && strings.Contains(r.URL.Query().Get("filters"), composeDirectory) {
					fields[composeProject] = "different"
				}
				items = append(items, object{"Id": name, "Labels": fields})
			}
			if has("other-directory") && !strings.Contains(r.URL.Query().Get("filters"), composeDirectory) {
				fields := labels("vpn-config")
				fields[composeDirectory] = "/another-directory"
				items = append(items, object{"Id": "foreign", "Labels": fields})
			}
			if has("old-name") && strings.Contains(r.URL.Query().Get("filters"), composeDirectory) {
				fields := labels("vpn-config")
				fields[composeProject] = "old-name"
				items = append(items, object{"Id": "old", "Labels": fields})
			}
			if has("duplicate") {
				items = append(items, object{"Id": "other", "Labels": labels("worker")})
			}
			if has("worker-running") {
				one := labels("worker")
				one["com.docker.compose.oneoff"] = "True"
				items = append(items, object{"Id": "once", "Labels": one})
			}
			_ = enc.Encode(items)
		case "/volumes":
			selector := r.URL.Query().Get("filters")
			if strings.Contains(selector, composeProject+"=fixture") {
				switch {
				case has("fail-retained"):
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				case has("legacy-volumes"):
					_ = enc.Encode(object{"Volumes": []object{{"Name": "fixture_chromler-state"}}})
				default:
					_ = enc.Encode(object{})
				}
				return
			}
			if !strings.Contains(selector, ownerProject+"=fixture") && !strings.Contains(selector, ownerDirectory+"="+f.dir) {
				t.Error("missing owner filter")
			}
			raw, err := os.ReadFile(filepath.Join(f.root, "volume-owner"))
			if err != nil {
				_ = enc.Encode(object{})
				return
			}
			project := "fixture"
			if has("conflicting-owner") && strings.Contains(selector, ownerDirectory+"=") {
				project = "another"
			}
			_ = enc.Encode(object{"Volumes": []object{{"Name": "chromler-owner-fixture", "Labels": object{ownerProject: project, ownerDirectory: strings.TrimSpace(string(raw))}}}})
		case "/volumes/create":
			var v struct {
				Name   string
				Labels map[string]string
			}
			if json.NewDecoder(r.Body).Decode(&v) != nil || v.Name != "chromler-owner-fixture" || v.Labels[ownerProject] != "fixture" || v.Labels[ownerDirectory] != f.dir || has("volume-owner") {
				t.Error("unexpected volume reservation")
			}
			if has("name-conflict") {
				v.Labels = nil
			} else if err := os.WriteFile(filepath.Join(f.root, "volume-owner"), []byte(f.dir+"\n"), 0600); err != nil {
				t.Error(err)
			}
			_ = enc.Encode(v)
		case "/events":
			if r.URL.Query().Get("since") == "" || !strings.Contains(r.URL.Query().Get("filters"), "fixture") {
				t.Error("missing event filters")
			}
			for _, pair := range [][2]string{{"other", "start"}, {"vpn", "health_status: healthy"}, {"worker", "exec_create: NEVER-PRINT"}, {"worker", "oom"}} {
				_ = enc.Encode(object{"Type": "container", "Action": pair[1], "Actor": object{"Attributes": labels(pair[0])}, "time": 100})
			}
		default:
			parts := strings.Split(path, "/")
			if len(parts) != 4 || parts[1] != "containers" || !has(parts[2]+"-running") {
				t.Errorf("unexpected endpoint %s", path)
				http.NotFound(w, r)
				return
			}
			if parts[3] == "stats" {
				oneShot := r.URL.Query().Get("one-shot") == "true"
				if r.URL.Query().Get("stream") != "false" || has("worker-only") && (!oneShot || parts[2] != "worker") {
					t.Error("unexpected stats request")
				}
				if has("next-sample") {
					if !oneShot {
						t.Error("refresh requested another pair of CPU samples")
					}
					fmt.Fprint(w, `{"read":"2026-01-02T03:04:07Z","cpu_stats":{"online_cpus":2,"cpu_usage":{"total_usage":175},"system_cpu_usage":500},"pids_stats":{"current":12}}`)
					return
				}
				if oneShot {
					fmt.Fprint(w, `{"read":"2026-01-02T03:04:05Z","memory_stats":{"usage":4194304},"pids_stats":{"current":9}}`)
					return
				}
				fmt.Fprint(w, `{"read":"2026-01-02T03:04:05Z","cpu_stats":{"online_cpus":2,"cpu_usage":{"total_usage":150},"system_cpu_usage":300},"precpu_stats":{"cpu_usage":{"total_usage":100},"system_cpu_usage":100},"memory_stats":{"usage":5242880,"limit":10485760,"stats":{"inactive_file":1048576}},"pids_stats":{"current":9},"networks":{"eth0":{"rx_bytes":12,"tx_bytes":21}}}`)
				return
			}
			network := "container:vpn"
			if has("detached") {
				network = "container:previous-vpn"
			}
			_ = enc.Encode(object{"Id": parts[2], "State": object{"Status": "running", "StartedAt": "2026-01-02T03:00:00Z", "Health": object{"Status": "healthy", "Log": []object{{"Output": "NEVER-PRINT"}}}},
				"RestartCount": 2, "Config": object{"Env": []string{"TOKEN=NEVER-PRINT"}}, "HostConfig": object{"NetworkMode": network, "Memory": 2147483648, "ShmSize": 268435456},
				"Mounts": []object{{"Destination": "/app/state", "RW": true}, {"Destination": "/app/browsers", "RW": true}}})
		}
	})
	server := &http.Server{Handler: handler}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })
}

func liveFixture(t *testing.T) fixture {
	t.Helper()
	f := newFixture(t)
	f.install("--http-provider", "airvpn")
	for _, name := range monitoredServices {
		f.write(name+"-running", "")
	}
	f.write("dashboard", strings.Replace(sampleSnapshot, "mullvad", "airvpn", 1))
	f.write("compose-log", "")
	return f
}

func (f fixture) outputFor(args ...string) string {
	f.t.Helper()
	out, err := streams(f.t, "", func() error { return f.command(args...) })
	check(f.t, err)
	if strings.Contains(out, "NEVER-PRINT") {
		f.t.Fatal("private detail in CLI output")
	}
	return out
}

func TestEngineCommands(t *testing.T) {
	f := liveFixture(t)
	f.write("worker-only", "")
	plain := f.outputFor("doctor")
	f.remove("worker-only")
	t.Log("\n" + plain)
	if !strings.Contains(plain, "Overall  OK") || !strings.Contains(plain, "Healthy (Gluetun)") {
		t.Fatal(plain)
	}
	if !strings.Contains(plain, "4.0 MiB RAM · 9 PIDs") {
		t.Fatal(plain)
	}
	for _, cmd := range []string{"status --json", "vpn status --json", "doctor --json", "stats --json"} {
		out := f.outputFor(strings.Fields(cmd)...)
		if !json.Valid([]byte(out)) || strings.Contains(out, "catalog.example") || !strings.Contains(out, "sharedMemoryBytes") {
			t.Fatal(out)
		}
	}
	if out := f.outputFor("stats"); !strings.Contains(out, "50.0%") || !strings.Contains(out, "4.0 / 10.0 MiB") {
		t.Fatal(out)
	}
	f.write("fail-containers-worker-json", "")
	if out := f.outputFor("events", "--since", "30m"); !strings.Contains(out, "oom") || !strings.Contains(out, "health_status: healthy") || strings.Contains(out, "other") {
		t.Fatal(out)
	}
	f.remove("fail-containers-worker-json")
	if out := f.outputFor("vpn", "status"); !strings.Contains(out, "Sweden") {
		t.Fatal(out)
	}
	f.absent("check-vpn", "validate", " up ", " stop ", "--observe", " run ", "restart")
	if exists(filepath.Join(f.root, "volume-owner")) {
		t.Fatal("inspection reserved Docker state")
	}
	f.ok("logs", "vpn", "--since", "5m")
	f.assertLog("logs --follow --since 5m vpn")
	for _, args := range [][]string{{"events", "--since", "-1m"}, {"logs", "--since", "bad"}, {"vpn"}, {"doctor", "--since", "5m"}} {
		if err := f.command(args...); ExitCode(err) != 2 {
			t.Fatal(args, err)
		}
	}
}

func TestEngineFailures(t *testing.T) {
	f := liveFixture(t)
	for _, name := range []string{"foreign", "duplicate", "fail-containers-json", "fail-volumes", "fail-containers-worker-json"} {
		f.write(name, "")
		f.fail("status")
		f.absent("dashboard-data")
		f.remove(name)
	}
	f.write("fail-events", "")
	f.fail("events")
	f.remove("fail-events")
	f.write("fail-containers-worker-stats", "")
	if out := f.outputFor("stats"); !strings.Contains(out, "Statistics unavailable") {
		t.Fatal(out)
	}
	withBrokenOutput(t, func() {
		f.fail("events", "--since", "2m")
		f.fail("doctor")
	})
	t.Setenv("DOCKER_API_VERSION", "invalid")
	f.fail("status")
	t.Setenv("DOCKER_API_VERSION", "")
	t.Setenv("FAIL_MATCH", "context inspect")
	f.fail("status")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "ssh://fixture")
	f.fail("status")
	d := deployment{dir: f.path("missing")}
	_, err := d.ownedContainers(t.Context(), nil, project{}, checkOwner)
	if err == nil || d.events(t.Context(), nil, project{}, "") == nil {
		t.Fatal("missing deployment accepted")
	}
}

func TestDeploymentDockerCalls(t *testing.T) {
	f := newFixture(t)
	f.install()
	// With an explicit Unix endpoint the host already knows how to connect.
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "unix://"+os.Getenv("ENGINE_SOCKET"))
	t.Setenv("FAIL_MATCH", "context inspect")
	for _, args := range [][]string{{"validate"}, {"validate"}, {"check", "browser"}, {"start"}, {"logs", "worker"}, {"down"}} {
		f.write("compose-log", "")
		f.ok(args...)
		if strings.Count(f.read("compose-log"), "config --format json") != 1 {
			t.Fatalf("%v must resolve the Compose project once", args)
		}
	}
}

func TestInactiveServices(t *testing.T) {
	f := liveFixture(t)
	for _, name := range monitoredServices {
		f.remove(name + "-running")
	}
	if out := f.outputFor("status"); !strings.Contains(out, "Worker stopped") || !strings.Contains(out, "No service containers") {
		t.Fatal(out)
	}
	out, err := streams(t, "", func() error { return f.command("doctor", "--json") })
	if ExitCode(err) != 1 || !strings.Contains(out, `"result": "error"`) {
		t.Fatal(out, err)
	}
	f.write("http-vpn-running", "")
	f.ok("config", "set", "vpns.browser.enabled", "false")
	if out := f.outputFor("doctor"); !strings.Contains(out, "Overall  OK") {
		t.Fatal(out)
	}
	f.absent("dashboard-data", "check-vpn")
}

func TestResourceReadouts(t *testing.T) {
	var s container.StatsResponse
	s.MemoryStats.Usage = 128
	s.MemoryStats.Stats = map[string]uint64{"total_inactive_file": 28}
	if used := usageOf(s); used.CPU != nil || used.Memory != 100 {
		t.Fatal(used)
	}
	items := inventory{"worker": {State: "running", OOMKilled: true, Usage: usageOf(s)}, "vpn": {State: "exited"}}
	inventory{"vpn": items["vpn"]}.sample(t.Context(), nil, nil)
	rows := strings.Join(items.rows(palette(false), 42, true), "\n")
	if !strings.Contains(rows, "OOM killed") || !strings.Contains(rows, "CPU —") {
		t.Fatal(rows)
	}
	f := liveFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	api, err := openEngine(ctx)
	check(t, err)
	defer api.Close()
	items, err = f.resources(ctx, api, project{Name: "fixture"}, nil)
	check(t, err)
	if v := items["worker"].Usage; v.Received != 12 || v.Sent != 21 || v.PIDs != 9 {
		t.Fatal(v)
	}
}

func TestDashboardResamplesChangedContainers(t *testing.T) {
	f := liveFixture(t)
	api, err := openEngine(t.Context())
	check(t, err)
	defer api.Close()
	read := func(previous inventory) inventory {
		t.Helper()
		items, err := f.resources(t.Context(), api, project{Name: "fixture"}, previous)
		check(t, err)
		for name, item := range items {
			if item.Usage == nil || item.Usage.CPU == nil || *item.Usage.CPU != 50 {
				t.Fatalf("missing fresh CPU pair for %s", name)
			}
		}
		return items
	}
	previous := read(nil)
	previous["worker"].id = "previous-worker"
	previous["vpn"].Restarts--
	previous["http-vpn"].StartedAt = "2026-01-02T02:00:00Z"
	previous = read(previous)
	previous["worker"].Usage = nil
	previous["vpn"].Usage.systemCPU = 0
	previous["http-vpn"].StartedAt = ""
	read(previous)
}
