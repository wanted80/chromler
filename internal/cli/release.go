package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const release = "ghcr.io/wanted80/chromler"
const local = "chromler:local"

var imagePattern = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._/:@-]*$")
var digestPattern = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
var idPattern = regexp.MustCompile("^[A-Fa-f0-9]{64}$")

func official(image string) bool {
	return image == release || strings.HasPrefix(image, release+":") || strings.HasPrefix(image, release+"@")
}

func prepareImage(image string, pull bool) error {
	if !imagePattern.MatchString(image) {
		return input("Invalid Docker image reference.")
	}
	if !pull {
		if err := docker("image", "inspect", image).Run(); err == nil {
			return nil
		}
		if image == local {
			return dockerError("Build chromler:local with --build CHECKOUT first.")
		}
	}
	return run(docker("pull", image))
}

func (o installOptions) selectImage(update bool) (string, error) {
	if o.build != "" {
		if !exists(filepath.Join(o.build, "Dockerfile")) {
			return "", input("The selected checkout has no Dockerfile.")
		}
		return local, run(docker("build", "--tag", local, o.build))
	}
	if o.image != "" {
		return o.image, prepareImage(o.image, update && o.image != local)
	}
	latest := release + ":latest"
	if err := prepareImage(latest, true); err != nil {
		return "", err
	}
	data, err := capture(docker("image", "inspect", "--format", "{{range .RepoDigests}}{{println .}}{{end}}", latest))
	if err != nil {
		return "", err
	}
	for _, digest := range strings.Fields(data) {
		if ref, ok := strings.CutPrefix(digest, release+"@"); ok && digestPattern.MatchString(ref) {
			return digest, nil
		}
	}
	return "", dockerError("Cannot pin the public Chromler image digest.")
}

func extract(image, dir string) error {
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	id, err := capture(docker("create", "--pull", "never", "--network", "none", "--entrypoint", "/bin/true", image))
	if err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if !idPattern.MatchString(id) {
		return dockerError("Docker returned an invalid container identifier.")
	}
	err = run(docker("cp", id+":/app/installation/.", dir))
	_, cleanup := capture(docker("rm", id))
	return errors.Join(err, cleanup)
}

type version [3]uint64

func (v version) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }
func parseVersion(s string) (version, error) {
	parts := strings.Split(s, ".")
	var v version
	bad := dockerError("Expected a Chromler image version in x.y.z format.")
	if len(parts) != 3 {
		return v, bad
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return v, bad
		}
		v[i] = n
	}
	return v, nil
}

func (d deployment) installedVersion() (version, error) {
	text, _, err := record(d.path(".env.example"))
	if err != nil {
		return version{}, err
	}
	for line := range strings.Lines(text) {
		if label, ok := strings.CutPrefix(line, "CHROMLER_IMAGE="+release+":"); ok {
			if parts := strings.Fields(label); len(parts) > 0 {
				return parseVersion(parts[0])
			}
		}
	}
	return version{}, invalid("Invalid Chromler release version in the installed .env.example.")
}

// Inspect a running container first. A mutable local tag may already identify
// a more recent image than the one actually serving requests.
func (d deployment) runtimeVersion(image string) (*version, error) {
	worker, err := d.output("ps", "--status", "running", "--quiet", "worker")
	if err != nil {
		return nil, err
	}
	kind, target := "image", image
	if id := strings.TrimSpace(worker); id != "" {
		kind, target = "container", id
	}
	data, err := docker(kind, "inspect", "--format", `{{index .Config.Labels "org.opencontainers.image.version"}}`, target).Output()
	if err != nil {
		var exit *exec.ExitError
		if kind == "image" && errors.As(err, &exit) {
			message := string(exit.Stderr)
			if strings.Contains(message, "No such image:") || strings.Contains(message, "No such object:") {
				return nil, nil
			}
		}
		return nil, dockerError("Cannot inspect the Chromler %s (%v).", kind, err)
	}
	v, err := parseVersion(strings.TrimSpace(string(data)))
	return &v, err
}

func latestRelease() (version, string, error) {
	output, err := capture(docker("buildx", "imagetools", "inspect", release+":latest", "--format", `{{.Manifest.Digest}} {{range .Image}}{{index .Config.Labels "org.opencontainers.image.version"}} {{end}}`))
	if err != nil {
		return version{}, "", err
	}
	// Empty platform labels must remain visible when comparing the versions.
	parts := strings.Split(strings.TrimSuffix(strings.TrimRight(output, "\r\n"), " "), " ")
	if len(parts) < 2 || !digestPattern.MatchString(parts[0]) || parts[1] == "" || slices.ContainsFunc(parts[2:], func(s string) bool { return s != parts[1] }) {
		return version{}, "", dockerError("Missing or inconsistent Chromler release metadata.")
	}
	v, err := parseVersion(parts[1])
	return v, release + "@" + parts[0], err
}

type upgrade struct {
	component, image string
	current, target  version
}

func (u upgrade) action() string {
	if u.current == u.target {
		return fmt.Sprintf("Restore the Chromler %s image", u.target)
	}
	return fmt.Sprintf("Update %s from %s to %s", u.component, u.current, u.target)
}

func (d deployment) available(image string, useBundle bool) (*upgrade, error) {
	runtime, err := d.runtimeVersion(image)
	if err != nil {
		return nil, err
	}
	var installed version
	if useBundle {
		installed, err = d.installedVersion()
		if err != nil {
			return nil, err
		}
	} else if runtime != nil {
		installed = *runtime
	} else {
		return nil, dockerError("The configured Chromler image is missing locally.")
	}
	progress("Release", "Checking the latest stable Chromler version")
	target, pinned, err := latestRelease()
	if err != nil {
		return nil, err
	}
	active := installed
	if runtime == nil {
		fmt.Println("The configured Chromler image is missing locally.")
	} else {
		active = *runtime
		if installed != active {
			fmt.Printf("Chromler CLI and deployment files are at %s and the runtime is at %s.\n", installed, active)
		}
	}
	newer, current := installed, active
	component := "Chromler"
	switch slices.Compare(installed[:], active[:]) {
	case -1:
		newer, current = active, installed
		component = "Chromler deployment"
	case 1:
		component = "Chromler runtime"
	}
	if slices.Compare(newer[:], target[:]) > 0 {
		fmt.Printf("Chromler %s is newer than the latest stable release %s.\n", newer, target)
		return nil, nil
	}
	if current == target && runtime != nil {
		fmt.Printf("Chromler %s is up to date.\n", installed)
		return nil, nil
	}
	return &upgrade{component, pinned, current, target}, nil
}

func (d deployment) outdated() error {
	p, err := d.project("")
	if err != nil {
		return err
	}
	image, err := p.image()
	if err != nil {
		return err
	}
	managed, err := d.managed()
	if err != nil {
		return err
	}
	tracked := managed && official(image)
	u, err := d.available(image, tracked)
	if err != nil || u == nil {
		return err
	}
	fmt.Printf("%s %s is installed. Latest stable release is %s.\n", u.component, u.current, u.target)
	if tracked {
		action := "upgrade"
		if u.current == u.target {
			action = "restore the image"
		}
		fmt.Printf("Run chromler update to %s.\n", action)
	}
	return nil
}

func (d deployment) selectUpdate(yes bool) (string, error) {
	p, err := d.project("")
	if err != nil {
		return "", err
	}
	image, err := p.image()
	if err != nil || !official(image) {
		return image, err
	}
	u, err := d.available(image, true)
	if err != nil || u == nil {
		return "", err
	}
	if !yes {
		fmt.Fprintf(os.Stderr, "%s and restart services? [y/N] ", u.action())
		answer := bufio.NewScanner(os.Stdin)
		if !answer.Scan() {
			return "", input("No confirmation received. Use chromler update --yes for unattended updates.")
		}
		switch strings.ToLower(strings.TrimSpace(answer.Text())) {
		case "yes", "y":
		default:
			fmt.Println("Update cancelled.")
			return "", nil
		}
	}
	progress("Release", u.action())
	return u.image, nil
}
