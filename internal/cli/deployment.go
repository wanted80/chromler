package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

type failure struct {
	code    int
	message string
}

func (e *failure) Error() string                   { return e.message }
func (e *failure) ExitCode() int                   { return e.code }
func input(format string, args ...any) error       { return &failure{2, fmt.Sprintf(format, args...)} }
func invalid(format string, args ...any) error     { return &failure{3, fmt.Sprintf(format, args...)} }
func dockerError(format string, args ...any) error { return &failure{5, fmt.Sprintf(format, args...)} }

type deployment struct{ dir string }

func (d deployment) path(file string) string { return filepath.Join(d.dir, file) }

func resolveDeployment(dir string, installing bool, executable func() (string, error)) (deployment, error) {
	if dir == "" {
		exe, err := executable()
		if err != nil {
			return deployment{}, err
		}
		dir, err = installedDirectory(exe)
		if err != nil {
			return deployment{}, err
		}
		if dir == "" {
			switch {
			case !installing && exists(".env") && exists("compose.yaml"):
				dir = "."
			case filepath.IsAbs(os.Getenv("XDG_DATA_HOME")):
				dir = filepath.Join(os.Getenv("XDG_DATA_HOME"), "chromler")
			default:
				home, err := os.UserHomeDir()
				if err != nil {
					return deployment{}, err
				}
				dir = filepath.Join(home, ".local/share/chromler")
			}
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return deployment{}, err
	}
	if !validPath(abs) || filepath.Dir(abs) == abs {
		return deployment{}, input("Choose a UTF-8 deployment path with a parent and no line breaks.")
	}
	return deployment{abs}, nil
}

func installedDirectory(exe string) (string, error) {
	dir, present, err := record(filepath.Join(filepath.Dir(exe), receipt))
	if err != nil || !present {
		return "", err
	}
	if !filepath.IsAbs(dir) || !validPath(dir) {
		return "", invalid("Invalid Chromler deployment record. Use --dir to select a deployment.")
	}
	return dir, nil
}

func validPath(path string) bool { return utf8.ValidString(path) && !strings.ContainsAny(path, "\r\n") }
func exists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func regular(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err == nil && !info.Mode().IsRegular() {
		return nil, input("Expected a regular file at %s.", path)
	}
	return info, err
}

// Empty records and absent records have different meanings. In particular,
// an empty launcher receipt must never select an unrelated deployment.
func record(path string) (string, bool, error) {
	f, _, err := openRegular(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	return strings.TrimRight(string(data), "\n"), true, err
}

func (d deployment) managed() (bool, error) {
	name, present, err := record(d.path(".chromler-install"))
	if err != nil || !present {
		return false, err
	}
	if name != "chromler" {
		return false, invalid("Invalid Chromler installation marker.")
	}
	return true, nil
}

func (d deployment) requireFiles() error {
	if !exists(d.path("compose.yaml")) || !exists(d.path(".env")) {
		return input("Missing compose.yaml or .env in %s. Run chromler install, or select a deployment with --dir.", d.dir)
	}
	return nil
}

func (d deployment) lock() (*os.File, error) {
	path := filepath.Join(filepath.Dir(d.dir), "."+filepath.Base(d.dir)+".chromler.lock")
	if _, err := regular(path); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		return nil, input("Cannot lock the deployment. %v", err)
	}
	return file, nil
}

func docker(args ...string) *exec.Cmd { return exec.Command("docker", args...) }

// Give the failing operation, never the complete argument list or input.
func action(c *exec.Cmd) string {
	if filepath.Base(c.Path) != "docker" || len(c.Args) < 2 {
		return filepath.Base(c.Path)
	}
	if c.Args[1] == "compose" {
		for i := 2; i < len(c.Args); i += 2 {
			if !strings.HasPrefix(c.Args[i], "-") {
				return "docker compose " + c.Args[i]
			}
		}
	}
	return "docker " + c.Args[1]
}

func commandFailure(c *exec.Cmd, err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return dockerError("%s failed (%v).", action(c), err)
	}
	return fmt.Errorf("%s failed: %w", action(c), err)
}

func run(c *exec.Cmd) error {
	if c.Stdin == nil {
		c.Stdin = os.Stdin
	}
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	if err := c.Run(); err != nil {
		return commandFailure(c, err)
	}
	return nil
}

func capture(c *exec.Cmd) (string, error) {
	c.Stderr = os.Stderr
	out, err := c.Output()
	if err != nil {
		return "", commandFailure(c, err)
	}
	if !utf8.Valid(out) {
		return "", dockerError("Docker returned invalid text.")
	}
	return string(out), nil
}

func (d deployment) composeCmd(ctx context.Context, file string, args ...string) (*exec.Cmd, error) {
	managed, err := d.managed()
	if err != nil {
		return nil, err
	}
	dir, err := filepath.EvalSymlinks(d.dir)
	if err != nil {
		return nil, err
	}
	if file == "" {
		file = d.path("compose.yaml")
	}
	flags := []string{"compose", "--project-directory", d.dir, "--env-file", d.path(".env"), "-f", file, "--profile", "http"}
	c := exec.CommandContext(ctx, "docker", append(flags, args...)...)
	// A Compose plugin may retain the output pipes if the parent is killed.
	c.WaitDelay = time.Second
	c.Env = []string{"CHROMLER_DEPLOYMENT_DIR=" + dir}
	for _, v := range os.Environ() {
		key, _, _ := strings.Cut(v, "=")
		if key == "COMPOSE_PROJECT_NAME" || key == "CHROMLER_DEPLOYMENT_DIR" || (managed && key == "CHROMLER_IMAGE") {
			continue
		}
		c.Env = append(c.Env, v)
	}
	return c, nil
}

func (d deployment) compose(args ...string) error { return d.pipe(nil, args...) }
func (d deployment) pipe(body []byte, args ...string) error {
	c, err := d.composeCmd(context.Background(), "", args...)
	if err != nil {
		return err
	}
	if body != nil {
		c.Stdin = bytes.NewReader(body)
	}
	return run(c)
}

func (d deployment) output(args ...string) (string, error) {
	return d.composeOutput(context.Background(), "", args...)
}

func (d deployment) composeOutput(ctx context.Context, file string, args ...string) (string, error) {
	c, err := d.composeCmd(ctx, file, args...)
	if err != nil {
		return "", err
	}
	out, err := capture(c)
	if ctx.Err() == context.DeadlineExceeded {
		return "", dockerError("%s timed out.", action(c))
	}
	return out, err
}

type project struct {
	Name     string
	Services map[string]struct {
		Image      string
		Entrypoint []string
		Volumes    []struct{ Type, Target, Source string }
	}
}

func (d deployment) project(file string) (project, error) {
	return d.projectContext(context.Background(), file)
}

func (d deployment) projectContext(ctx context.Context, file string) (project, error) {
	var p project
	if file == "" {
		if err := d.requireFiles(); err != nil {
			return p, err
		}
	}
	data, err := d.composeOutput(ctx, file, "--profile", "*", "config", "--format", "json")
	if err != nil {
		return p, err
	}
	if json.Unmarshal([]byte(data), &p) != nil || p.Name == "" {
		return p, invalid("Docker Compose returned invalid configuration JSON.")
	}
	return p, nil
}

func (p project) image() (string, error) {
	image := p.Services["vpn-config"].Image
	if !imagePattern.MatchString(image) {
		return "", invalid("The vpn-config service has no valid image.")
	}
	return image, nil
}

func (d deployment) configMount(p project) (string, error) {
	for _, v := range p.Services["worker"].Volumes {
		if v.Type == "bind" && v.Target == "/app/config.jsonc" && v.Source != "" {
			if filepath.IsAbs(v.Source) {
				return v.Source, nil
			}
			return d.path(v.Source), nil
		}
	}
	return "", invalid("The worker has no configuration file bind mount.")
}

type ownership int

const (
	checkOwner ownership = iota
	previewReservation
	reserve
	preserve
	ownerProject     = "io.chromler.owner.project"
	ownerDirectory   = "io.chromler.owner.directory"
	composeProject   = "com.docker.compose.project"
	composeDirectory = composeProject + ".working_dir"
)

func (d deployment) owner(mode ownership) error {
	p, err := d.project("")
	if err != nil {
		return err
	}
	return d.ownProject(p, mode)
}
