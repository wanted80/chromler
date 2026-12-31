package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wanted80/chromler"
	"github.com/wanted80/chromler/internal/config"
	"github.com/wanted80/chromler/internal/model"
	"github.com/wanted80/chromler/internal/vpn"
)

// ErrReported means that a structured error has already been written.
var ErrReported = errors.New("worker request failed")

const containerUsage = `Usage: chromler <url> [--allow-origin=https://…] [--timeout=<ms>] [--expect-selector=<css>]
       chromler --browser-version [--fingerprint-profile=<id|native|random>]

  --allow-origin=<origin>    Permit another top-level redirect origin. Repeat as needed.
  --timeout=<ms>             Set the navigation timeout on the worker.
  --response-type=json       Return the original JSON document.
  --expect-selector=<css>    Require matching HTML content.
  --extra-block-status=<n>   Select an additional blocked status for this request.
  --browser-version          Show the installed CLI and browser versions.
  -h, --help                 Show this help message.
  -v, --version              Show the CLI version.`

// Container is the restricted command surface in the runtime image. All
// navigation and maintenance requests are submitted once to the coordinator.
func Container(args []string) error {
	return imagePaths{
		config: "/app/config.jsonc", chromium: "/usr/bin/chromium",
		browserStatus: "/run/vpn-status", httpStatus: "/run/http-vpn-status",
	}.execute(args)
}

// Keep the runtime mounts separate from request parsing. In particular,
// none of these paths are supplied by crawl options or environment variables.
type imagePaths struct {
	config, chromium          string
	browserStatus, httpStatus string
}

func (paths imagePaths) execute(args []string) error {
	if len(args) == 0 || slices.Contains(args, "--help") || slices.Contains(args, "-h") {
		fmt.Println(containerUsage)
		return nil
	}
	if strings.HasPrefix(args[0], "-") && slices.Contains(args, "--browser-version") {
		return paths.browserVersion(args)
	}
	switch args[0] {
	case "inspect-config":
		body, err := bounded(os.Stdin, 256<<10)
		if err != nil {
			return err
		}
		var s services
		if err := s.parse(body); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(object{"browser": s.browser, "http": s.http, "wait": s.wait})
	case "--version", "-v":
		fmt.Println(chromler.Version)
		return nil
	case "health":
		timeout, err := strconv.Atoi(os.Getenv("WORKER_HEALTH_REQUEST_TIMEOUT_MS"))
		if err != nil || timeout < 1 {
			timeout = 4000
		}
		_, _, err = readEndpoint("/healthz", 1<<20, timeout)
		return err
	case "dashboard-data", "operator":
		cfg, err := config.Load(paths.config)
		if err != nil {
			return err
		}
		if args[0] == "operator" {
			return operator(cfg, args[1:])
		}
		if len(args) > 2 || len(args) == 2 && args[1] != "--observe" {
			return errors.New("use --observe to request diagnostic observations")
		}
		return paths.dashboardData(cfg, len(args) == 2)
	case "submit":
		if len(args) != 2 || (args[1] != "json" && args[1] != "raw") {
			return errors.New("expected submit raw or submit json")
		}
		body, err := bounded(os.Stdin, 16<<10)
		if err != nil {
			return err
		}
		return submit(body, args[1] == "json", false, os.Stdout, os.Stderr)
	}
	request, err := containerRequest(args)
	if err != nil {
		return err
	}
	return submit(request, false, true, os.Stdout, os.Stderr)
}

// Version mode accepts the explicit 1.4.1 preset IDs. Automatic worker
// profiles are selected independently from the configured OS and country.
func (paths imagePaths) browserVersion(args []string) error {
	id, supplied := os.LookupEnv("CHROMLER_FINGERPRINT_PROFILE")
	for _, arg := range args {
		if arg == "--browser-version" {
			continue
		}
		id, supplied = strings.CutPrefix(arg, "--fingerprint-profile=")
		if !supplied {
			return errors.New("Unknown option or missing value\n" + containerUsage)
		}
	}
	id = strings.TrimSpace(id)
	presets, err := config.ParseBrowserPresets(chromler.BrowserPresets)
	if err != nil {
		return errors.New("could not read browser profile catalog")
	}
	if supplied && id != "native" && id != "random" {
		if !slices.ContainsFunc(presets, func(p config.BrowserPreset) bool { return p.ID == id }) {
			return errors.New("Error: Unknown fingerprint profile id\n" + containerUsage)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, paths.chromium, "--version").Output()
	version := regexp.MustCompile(`\b[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+\b`).Find(raw)
	if err != nil || version == nil {
		return errors.New("could not retrieve the image browser version")
	}
	fmt.Printf("%s (Chromium %s)\n", chromler.Version, version)
	return nil
}

func containerRequest(args []string) ([]byte, error) {
	var target string
	var origins []string
	var statuses []int
	body := object{}
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			if target != "" {
				return nil, errors.New("unexpected extra argument")
			}
			target = arg
			continue
		}
		key, value, ok := strings.Cut(arg, "=")
		if !ok || value == "" {
			return nil, errors.New("Unknown option or missing value\n" + containerUsage)
		}
		switch key {
		case "--allow-origin":
			origins = append(origins, value)
		case "--extra-block-status", "--timeout":
			number, err := strconv.Atoi(value)
			if err != nil || number <= 0 {
				return nil, errors.New("invalid status or timeout")
			}
			if key == "--timeout" {
				body["timeoutMs"] = number
			} else {
				statuses = append(statuses, number)
			}
		case "--expect-selector":
			body["expectedSelector"] = value
		case "--response-type":
			if value != "json" {
				return nil, errors.New("expected --response-type=json")
			}
			body["responseType"] = value
		default:
			return nil, errors.New("Unknown option. Configure browser and retry settings on the worker.\n" + containerUsage)
		}
	}
	u := model.WebURL(target)
	if u == nil || u.Scheme != "https" {
		return nil, errors.New("a valid HTTPS URL is required")
	}
	allowed := []string{u.Scheme + "://" + u.Host}
	for _, origin := range origins {
		if !slices.Contains(allowed, origin) {
			allowed = append(allowed, origin)
		}
	}
	body["url"], body["allowedOrigins"] = u.String(), allowed
	if len(statuses) > 0 {
		body["extraBlockStatuses"] = statuses
	}
	return requestBody(body)
}

// Both command transports enforce the worker's request size limit on the
// final encoded document, including escape sequences and metadata.
func requestBody(v object) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	if len(b) > 16<<10 {
		return nil, input("The request exceeds 16 KiB.")
	}
	return b, nil
}

func bounded(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, errors.New("message exceeded the size limit")
	}
	return data, err
}

// Only the fixed loopback worker or its private Unix socket may receive data.
// Never follow a redirect or consume proxy settings inherited by the process.
func call(endpoint, socket string, body []byte, envelope bool, limit int64, timeout time.Duration) ([]byte, *http.Response, error) {
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequest(method, "http://127.0.0.1:"+endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if envelope {
		req.Header.Set("Accept", "application/json")
	}
	transport := &http.Transport{DisableKeepAlives: true, DisableCompression: true}
	if socket != "" {
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}
	}
	client := http.Client{Transport: transport, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, nil, errors.New("could not contact the running worker")
	}
	defer res.Body.Close()
	data, err := bounded(res.Body, limit)
	return data, res, err
}

var privateDetail = regexp.MustCompile(`(?i)https?://[^\s]+|\b(proxy-authorization|authorization|set-cookie|cookie|password|passwd|secret|token|api[_-]?key)\s*[:=][^\r\n]*`)
var controlCharacters = regexp.MustCompile(`\p{Cc}+`)

// The URL command has a human-readable error channel. The host submit
// protocol forwards the original structured worker failure unchanged.
func crawlMessage(data []byte) string {
	var envelope struct{ Error struct{ Message string } }
	if json.Unmarshal(data, &envelope) != nil || envelope.Error.Message == "" {
		return "Unexpected response from the local worker"
	}
	message := privateDetail.ReplaceAllString(envelope.Error.Message, "[redacted]")
	return fmt.Sprintf("%.1024s", controlCharacters.ReplaceAllString(message, " "))
}

func submit(body []byte, envelope, container bool, out, errOut io.Writer) error {
	if len(body) > 16<<10 {
		return errors.New("crawl request exceeds 16 KiB")
	}
	port := "3000"
	if raw := os.Getenv("CHROMLER_API_PORT"); container && raw != "" {
		n, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || n == 0 {
			return errors.New("invalid local worker port")
		}
		port = strconv.Itoa(int(n))
	}
	// The worker enforces the full accepted request deadline including recovery.
	data, response, err := call(port+"/crawl", "", body, envelope, 32<<20, 0)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		if container {
			data = []byte("Crawl failed: " + crawlMessage(data) + "\n")
		}
		if _, err = errOut.Write(data); err != nil {
			return err
		}
		return ErrReported
	}
	if container && strings.HasPrefix(response.Header.Get("Content-Type"), "text/html") {
		data = append(data, '\n')
	}
	_, err = out.Write(data)
	return err
}

func readEndpoint(path string, limit int64, timeout int) (json.RawMessage, *http.Response, error) {
	data, r, err := call("3000"+path, "", nil, false, limit, time.Duration(timeout)*time.Millisecond)
	if err != nil {
		return nil, nil, err
	}
	if r.StatusCode != http.StatusOK || !json.Valid(data) {
		return nil, r, errors.New("worker status unavailable")
	}
	return data, r, nil
}

func appliedProvider(dir string) string {
	data, err := os.ReadFile(dir + "/applied.json")
	if err == nil {
		if provider, err := vpn.AppliedProvider(data); err == nil {
			return provider
		}
	}
	return "pending"
}

func (paths imagePaths) dashboardData(cfg config.Config, observe bool) error {
	status, _, err := readEndpoint("/status", 1<<20, statusTimeoutMs)
	if err != nil {
		status = json.RawMessage(`{"readinessError":"Worker status endpoint unavailable"}`)
	}
	var observations json.RawMessage
	if observe && cfg.Debug.Enabled {
		observations, _, err = readEndpoint("/debug/snapshot", 64<<10, cfg.Debug.HTTPTimeoutMs)
		if err != nil {
			observations = json.RawMessage(`{"unavailable":true}`)
		}
	}
	// A targeted HTTP apply can leave config.jsonc on the old bind mount.
	enabled := cfg.VPNs.HTTP.Enabled
	if exists(paths.httpStatus + "/disabled") {
		enabled = false
	} else if exists(paths.httpStatus + "/applied.json") {
		enabled = true
	}
	return json.NewEncoder(os.Stdout).Encode(object{
		"status": status, "browserProvider": appliedProvider(paths.browserStatus),
		"httpProvider": appliedProvider(paths.httpStatus), "httpEnabled": enabled,
		"debugEnabled": cfg.Debug.Enabled, "pollIntervalMs": cfg.Debug.PollIntervalMs, "observations": observations,
	})
}

func operator(cfg config.Config, args []string) error {
	if len(args) == 0 || !slices.Contains([]string{"check-vpn", "status", "update", "rollback", "creepjs", "sannysoft"}, args[0]) {
		return errors.New("unknown operator command")
	}
	command := object{"command": args[0]}
	var origins []string
	timeout := cfg.Chromler.HTTP.ControlTimeoutMs
	if args[0] == "check-vpn" {
		command["role"] = "browser"
		command["waitMs"] = 0
	}
	for _, flag := range args[1:] {
		key, value, _ := strings.Cut(flag, "=")
		switch {
		case flag == "--download-only":
			command["downloadOnly"] = true
		case flag == "--outside-window":
			command["outsideWindow"] = true
		case flag == "--role=http" || flag == "--role=browser":
			command["role"] = value
		case key == "--wait-ms":
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 {
				return errors.New("invalid wait time")
			}
			command["waitMs"] = min(n, timeout)
		case key == "--authorized-origin":
			origins = append(origins, value)
		default:
			return errors.New("unknown operator option")
		}
	}
	if len(origins) > 0 {
		command["authorizedOrigins"] = origins
	}
	body, err := requestBody(command)
	if err != nil {
		return err
	}
	data, response, err := call("3000/control", cfg.Chromler.StatePath+".sock", body, false, 32<<20, time.Duration(timeout)*time.Millisecond)
	if err != nil {
		return errors.New("operator command failed, check the running worker and local control socket")
	}
	var result any
	if json.Unmarshal(data, &result) != nil {
		return errors.New("invalid operator response")
	}
	if err = printJSON(result); err != nil {
		return err
	}
	obj, _ := result.(object)
	overall, hasResult := obj["overallResult"]
	diagnostic := args[0] == "creepjs" || args[0] == "sannysoft"
	if response.StatusCode != 200 || hasResult && overall != "PASS" || diagnostic && (!hasResult || obj["complete"] != true) {
		return ErrReported
	}
	return nil
}
